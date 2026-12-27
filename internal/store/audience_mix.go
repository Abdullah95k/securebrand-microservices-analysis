package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// The audience mix (owner D-101, L5b; docs/master/location-plan.md section
// 5): each Iraq day, for each account whose posts had comments in the
// window before it, its comments and distinct commenters, and its
// commenters by country and by language, on analysis.audience_mix.v1.
// Counts only: no commenter is named, and a value with fewer than
// audienceMinShare commenters is counted in "other".
//
// A commenter's country is their stated location (L1). Estimated ones join
// with L4, which must leave out the page itself, or every page's audience
// would look like its own country. A commenter's language is the one most
// of their comments in the window are in, on any page: from the local
// detector's labels (L2b, when on) and the comments the AI read
// (audienceLanguages); commenters_with_language says how many have one.

const audienceMinShare = 5

// AudienceMixStats counts one step of a run.
type AudienceMixStats struct {
	Accounts   int  // accounts worked out
	Records    int  // records written
	Unchanged  int  // records as last sent
	Tombstones int  // records withdrawn: no comments in the window
	Skipped    int  // not an account ID, or nothing to withdraw
	Finished   bool // the run for this window is done
	Busy       bool // another pod holds the run
}

// audienceWindow gives the window ending at the start of now's Iraq day:
// its end as a date and a time, and its first day.
func AudienceWindow(now time.Time, loc *time.Location, days int) (end time.Time, endDay, firstDay string) {
	n := now.In(loc)
	end = time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, loc)
	return end, end.Format(time.DateOnly), end.AddDate(0, 0, -days).Format(time.DateOnly)
}

// AudienceMixDue reports whether the window before today (Iraq time) is
// still to be worked out, from after past midnight: later comments of the
// day before are mostly in by then.
func (s *Store) AudienceMixDue(ctx context.Context, now time.Time, after time.Duration) (bool, error) {
	end, endDay, _ := AudienceWindow(now, s.Loc, 1)
	if now.Before(end.Add(after)) {
		return false, nil
	}
	var done bool
	err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.audience_mix_runs WHERE window_end = $1::date AND finished_at IS NOT NULL)`,
		endDay).Scan(&done)
	return !done, err
}

// AudienceMixStep does the next step of the run for the window before
// now's Iraq day, one pod at a time (an advisory lock): the first step
// works out each commenter's main language; each step then works out up to
// batch accounts and writes those that changed; once all are done,
// accounts with no comments in the window are withdrawn, up to batch a
// step, and the run is finished.
func (s *Store) AudienceMixStep(ctx context.Context, now time.Time, windowDays, batch int) (AudienceMixStats, error) {
	var st AudienceMixStats
	end, endDay, firstDay := AudienceWindow(now, s.Loc, windowDays)
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtext('analysis.audience_mix'))`).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			st.Busy = true
			return nil
		}
		var cursor int32
		var finished *time.Time
		err := tx.QueryRow(ctx, `SELECT cursor, finished_at FROM analysis.audience_mix_runs WHERE window_end = $1::date`, endDay).
			Scan(&cursor, &finished)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			if err := audienceLanguages(ctx, tx, end.AddDate(0, 0, -windowDays), end); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO analysis.audience_mix_runs (window_end) VALUES ($1::date)`, endDay); err != nil {
				return err
			}
		case err != nil:
			return err
		case finished != nil:
			st.Finished = true
			return nil
		}
		rows, err := tx.Query(ctx, `SELECT DISTINCT owner FROM analysis.audience_comments
			WHERE owner > $1 AND day >= $2::date AND day < $3::date ORDER BY owner LIMIT $4`, cursor, firstDay, endDay, batch)
		if err != nil {
			return err
		}
		owners, err := pgx.CollectRows(rows, pgx.RowTo[int32])
		if err != nil {
			return err
		}
		if len(owners) > 0 {
			if err := s.audienceMixes(ctx, tx, owners, end, endDay, firstDay, windowDays, now, &st); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `UPDATE analysis.audience_mix_runs SET cursor = $2, accounts = accounts + $3 WHERE window_end = $1::date`,
				endDay, owners[len(owners)-1], len(owners))
			return err
		}
		n, err := withdrawAudienceMixes(ctx, tx, endDay, batch, now)
		if err != nil {
			return err
		}
		st.Tombstones = n
		if n < batch {
			st.Finished = true
			_, err = tx.Exec(ctx, `UPDATE analysis.audience_mix_runs SET finished_at = $2 WHERE window_end = $1::date`, endDay, now)
		}
		return err
	})
	return st, err
}

// audienceLanguages works out each commenter's main language in the
// window: an Arabic dialect, other_arabic, "ar" when the dialect isn't
// known, another language's code, or "other". A tie goes to a dialect,
// then to the first value.
//
// It comes from the local detector's labels on the commenter's rows in the
// window, on any page (D-101 L2b), and from the comments the AI read
// (their current analysis, or what is kept of it once they have left): the
// detector's value, except that the AI's dialect wins over a plain "ar"; the
// AI's value alone for a commenter without labelled rows.
func audienceLanguages(ctx context.Context, tx pgx.Tx, from, to time.Time) error {
	if _, err := tx.Exec(ctx, `DELETE FROM analysis.audience_languages`); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO analysis.audience_languages (commenter, value)
		WITH detected AS (
			SELECT DISTINCT ON (c.commenter) c.commenter, v.value
			FROM (SELECT commenter, lang, count(*) AS n FROM analysis.audience_comments
				WHERE day >= $3::date AND day < $4::date AND lang > 0 GROUP BY 1, 2) c
			JOIN analysis.language_values v ON v.code = c.lang
			ORDER BY c.commenter, c.n DESC, v.value IN ('ar', 'other'), v.value),
		read AS (
			SELECT DISTINCT ON (v.commenter) v.commenter, v.value FROM (SELECT x.commenter, x.value, sum(x.n) AS n FROM (
				SELECT n.num AS commenter, h.value, h.n
				FROM (SELECT `+personID+` AS person, `+readLanguage+` AS value, count(*) AS n
				FROM analysis.analyses a
				JOIN analysis.content_items c ON c.created_at = a.created_at AND c.content_id = a.content_id
				`+personJoin+`
				WHERE a.is_current AND a.kind <> 'post' AND a.created_at >= $1 AND a.created_at < $2 AND c.author_id IS NOT NULL
				GROUP BY 1, 2) h
				JOIN analysis.account_numbers n ON n.account_id = h.person
				UNION ALL
				SELECT l.commenter, v.value, count(*) FROM analysis.audience_comments l
				JOIN analysis.language_values v ON v.code = l.read_flags >> `+strconv.Itoa(leftLanguage)+`
				JOIN analysis.account_numbers n ON n.num = l.commenter AND NOT starts_with(n.account_id, '`+codePrefix+`')
				WHERE l.read_text IS NOT NULL AND l.day >= $3::date AND l.day < $4::date GROUP BY 1, 2) x
				WHERE x.value <> '' GROUP BY 1, 2) v
			ORDER BY v.commenter, v.n DESC, v.value IN ('ar', 'other'), v.value)
		SELECT coalesce(d.commenter, r.commenter), CASE
				WHEN d.value IS NULL THEN r.value
				WHEN d.value = 'ar' AND r.value IN ('iraqi', 'gulf', 'levantine', 'egyptian', 'msa', 'other_arabic') THEN r.value
				ELSE d.value
			END
		FROM detected d FULL JOIN read r ON r.commenter = d.commenter`,
		from, to, from.Format(time.DateOnly), to.Format(time.DateOnly))
	return err
}

type audienceCount struct {
	value      string
	commenters int64
}

type audienceMixRow struct {
	accountID, handle, name string
	comments, commenters    int64
	located, withLanguage   int64
	countries, languages    []audienceCount
}

// audienceMixes works out the owners' mixes and writes those that changed.
func (s *Store) audienceMixes(ctx context.Context, tx pgx.Tx, owners []int32, end time.Time, endDay, firstDay string, windowDays int,
	now time.Time, st *AudienceMixStats) error {
	// The owners' numbers are held until the batch commits: an erasure
	// (which deletes the number) waits, so its tombstone comes after any
	// record written here; an owner erased before is left out.
	mixes := map[int32]*audienceMixRow{}
	rows, err := tx.Query(ctx, `SELECT n.num, n.account_id, coalesce(a.handle, ''), coalesce(a.display_name, '')
		FROM analysis.account_numbers n LEFT JOIN analysis.accounts a ON a.account_id = n.account_id
		WHERE n.num = ANY($1) ORDER BY n.num FOR SHARE OF n`, owners)
	if err != nil {
		return err
	}
	for rows.Next() {
		var num int32
		m := &audienceMixRow{}
		if err := rows.Scan(&num, &m.accountID, &m.handle, &m.name); err != nil {
			rows.Close()
			return err
		}
		mixes[num] = m
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	// One row per page for its totals (both grouped out: 3), per country
	// (1) and per language (2); a commenter without one is in the totals
	// only. A Facebook code counts for its comments, not as a commenter.
	rows, err = tx.Query(ctx, `WITH c AS (
			SELECT owner, commenter, count(*) AS n FROM analysis.audience_comments
			WHERE owner = ANY($1) AND day >= $2::date AND day < $3::date GROUP BY 1, 2),
		x AS (
			SELECT c.owner, c.n, l.country, g.value AS lang, coalesce(an.account_id LIKE $5 || '%', false) AS code FROM c
			LEFT JOIN analysis.account_numbers an ON an.num = c.commenter
			LEFT JOIN analysis.account_locations l ON l.account_id = an.account_id AND l.basis = $4 AND l.country IS NOT NULL
			LEFT JOIN analysis.audience_languages g ON g.commenter = c.commenter)
		SELECT owner, coalesce(country, ''), coalesce(lang, ''), GROUPING(country, lang), count(*) FILTER (WHERE NOT code), sum(n)::bigint
		FROM x GROUP BY GROUPING SETS ((owner), (owner, country), (owner, lang))`,
		owners, firstDay, endDay, int16(analysisv1.LocationBasis_LOCATION_BASIS_STATED), codePrefix)
	if err != nil {
		return err
	}
	for rows.Next() {
		var num int32
		var country, lang string
		var set int32
		var commenters, comments int64
		if err := rows.Scan(&num, &country, &lang, &set, &commenters, &comments); err != nil {
			rows.Close()
			return err
		}
		m := mixes[num]
		if m == nil {
			continue // erased since
		}
		switch {
		case set == 3:
			m.comments, m.commenters = comments, commenters
		case commenters == 0:
		case set == 1 && country != "":
			m.located += commenters
			m.countries = append(m.countries, audienceCount{country, commenters})
		case set == 2 && lang != "":
			m.withLanguage += commenters
			m.languages = append(m.languages, audienceCount{lang, commenters})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	ids := make([]string, 0, len(mixes))
	for _, num := range owners {
		if m := mixes[num]; m != nil {
			ids = append(ids, m.accountID)
		}
	}
	last := map[string]audienceSent{}
	rows, err = tx.Query(ctx, `SELECT account_id, version, hash FROM analysis.audience_mix_published WHERE account_id = ANY($1)
		ORDER BY account_id FOR UPDATE`, ids)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id string
		var p audienceSent
		if err := rows.Scan(&id, &p.version, &p.hash); err != nil {
			rows.Close()
			return err
		}
		last[id] = p
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, num := range owners {
		m := mixes[num]
		if m == nil {
			continue
		}
		st.Accounts++
		if !accountKind(m.accountID) {
			st.Skipped++
			continue
		}
		if err := sendAudienceMix(ctx, tx, m, last[m.accountID], end, endDay, windowDays, now, st); err != nil {
			return err
		}
	}
	return nil
}

type audienceSent struct {
	version int
	hash    []byte
}

// sendAudienceMix writes an account's mix to the outbox if it changed since
// last sent (each record sent takes the next version), and notes that the
// account had comments in this window.
func sendAudienceMix(ctx context.Context, tx pgx.Tx, m *audienceMixRow, last audienceSent, end time.Time, endDay string, windowDays int,
	now time.Time, st *AudienceMixStats) error {
	msg := audienceMixRecord(m, windowDays)
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(msg)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(b)
	if last.hash != nil && bytes.Equal(last.hash, sum[:]) {
		st.Unchanged++
		_, err := tx.Exec(ctx, `UPDATE analysis.audience_mix_published SET seen_window = $2::date WHERE account_id = $1`, m.accountID, endDay)
		return err
	}
	version := nextVersion(last.version, now)
	msg.EventId = fmt.Sprintf("%s:%d", m.accountID, version)
	msg.WindowEnd = timestamppb.New(end)
	msg.ComputedAt = timestamppb.New(now)
	msg.Provenance = &analysisv1.Provenance{Producer: Producer, ProducerVersion: ProducerVersion, AnalyzedAt: timestamppb.New(now),
		Purpose: "current", AnalysisVersion: uint32(version)} // #nosec G115 -- a count of changes
	if err := outbox(ctx, tx, topics.AnalysisAudienceMix, m.accountID, msg); err != nil {
		return err
	}
	st.Records++
	_, err = tx.Exec(ctx, `INSERT INTO analysis.audience_mix_published (account_id, version, hash, seen_window, published_at)
		VALUES ($1, $2, $3, $4::date, $5)
		ON CONFLICT (account_id) DO UPDATE SET version = EXCLUDED.version, hash = EXCLUDED.hash, seen_window = EXCLUDED.seen_window,
			published_at = EXCLUDED.published_at`, m.accountID, version, sum[:], endDay, now)
	return err
}

// audienceMixRecord builds an account's record without what the hash
// leaves out (its event ID, window_end, computed_at and provenance): a
// record the same as the day before isn't sent again.
func audienceMixRecord(m *audienceMixRow, windowDays int) *analysisv1.AudienceMix {
	platform, _, _ := strings.Cut(m.accountID, ":")
	return &analysisv1.AudienceMix{Platform: platform, AccountId: m.accountID, WindowDays: int32(windowDays), // #nosec G115 -- validated
		Comments: m.comments, Commenters: m.commenters,
		CommentersLocated: m.located, Countries: audienceShares(m.countries, m.located),
		CommentersWithLanguage: m.withLanguage, Languages: audienceShares(m.languages, m.withLanguage),
		AccountHandle: m.handle, AccountName: m.name}
}

// audienceShares gives the values with at least audienceMinShare
// commenters, the most first, and the rest in "other", last.
func audienceShares(counts []audienceCount, of int64) []*analysisv1.AudienceShare {
	if of == 0 {
		return nil
	}
	var out []*analysisv1.AudienceShare
	var other int64
	for _, c := range counts {
		if c.value == "other" || c.commenters < audienceMinShare {
			other += c.commenters
			continue
		}
		out = append(out, &analysisv1.AudienceShare{Value: c.value, Commenters: c.commenters})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Commenters != out[j].Commenters {
			return out[i].Commenters > out[j].Commenters
		}
		return out[i].Value < out[j].Value
	})
	if other > 0 {
		out = append(out, &analysisv1.AudienceShare{Value: "other", Commenters: other})
	}
	for _, s := range out {
		s.Share = float32(float64(s.Commenters) / float64(of))
	}
	return out
}

// withdrawAudienceMixes sends a tombstone for up to batch accounts whose
// record went out but which had no comments in this window, keeping their
// version.
func withdrawAudienceMixes(ctx context.Context, tx pgx.Tx, endDay string, batch int, now time.Time) (int, error) {
	rows, err := tx.Query(ctx, `UPDATE analysis.audience_mix_published SET hash = NULL, published_at = $3
		WHERE account_id IN (SELECT account_id FROM analysis.audience_mix_published
			WHERE hash IS NOT NULL AND seen_window < $1::date ORDER BY account_id LIMIT $2 FOR UPDATE)
		RETURNING account_id`, endDay, batch, now)
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		if err := audienceMixTombstone(ctx, tx, id); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

func audienceMixTombstone(ctx context.Context, tx pgx.Tx, id string) error {
	_, err := tx.Exec(ctx, `INSERT INTO analysis.outbox (topic, key, type, payload) VALUES ($1, $2, $3, NULL)`,
		topics.AnalysisAudienceMix, id, string(proto.MessageName(&analysisv1.AudienceMix{})))
	return err
}

// eraseAudienceMix withdraws an erased account's mix at once, if one went
// out, and forgets what was sent (D-098).
func eraseAudienceMix(ctx context.Context, tx pgx.Tx, id string) (bool, error) {
	var hash []byte
	err := tx.QueryRow(ctx, `DELETE FROM analysis.audience_mix_published WHERE account_id = $1 RETURNING hash`, id).Scan(&hash)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && hash == nil {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, audienceMixTombstone(ctx, tx, id)
}
