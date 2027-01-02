package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	contracts "github.com/abdullah95k/securebrand-contracts"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	discoveryv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/discovery/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/adapter"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// Candidate scores (the owner, 20 Dec 2026): discovery's candidates and the
// accounts' profiles are kept here; the candidates job (internal/candidates)
// scores them, and each new score goes out on analysis.candidate_score.v1,
// keyed as the candidate record, in the same transaction (the outbox).

// RouteCandidates names the candidate scores in their provenance.
const RouteCandidates = "candidate_score"

// UpsertAccountProfiles stores accounts' own records (content.account.v1):
// handle, name, link and bio, the latest observation winning
// (envelope.version). A partial record never blanks a stored value; a full
// one without a bio clears the stored bio. Candidates of the accounts
// written are marked to be scored again. It returns how many were written.
func (s *Store) UpsertAccountProfiles(ctx context.Context, ps []core.AccountProfile) (int, error) {
	if len(ps) == 0 {
		return 0, nil
	}
	// The latest per account, in ID order (two batches lock in one order).
	latest := map[string]core.AccountProfile{}
	for _, p := range ps {
		if old, ok := latest[p.ID]; !ok || p.Version >= old.Version {
			latest[p.ID] = p
		}
	}
	ids := make([]string, 0, len(latest))
	for id := range latest {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var written []string
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		// An erased account's profile is never stored again (D-098).
		sup, err := s.suppressions(ctx, tx, ids)
		if err != nil {
			return err
		}
		b := &pgx.Batch{}
		for _, id := range ids {
			if _, erased := sup[id]; erased {
				s.countReplaced("profiles", 1)
				continue
			}
			p := latest[id]
			b.Queue(`INSERT INTO analysis.accounts (account_id, platform, handle, display_name, url, bio, bio_language, profile_version)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
				ON CONFLICT (account_id) DO UPDATE SET handle = coalesce(EXCLUDED.handle, analysis.accounts.handle),
					display_name = coalesce(EXCLUDED.display_name, analysis.accounts.display_name),
					url = coalesce(EXCLUDED.url, analysis.accounts.url),
					bio = CASE WHEN $9 THEN coalesce(EXCLUDED.bio, analysis.accounts.bio) ELSE EXCLUDED.bio END,
					bio_language = CASE WHEN $9 THEN coalesce(EXCLUDED.bio_language, analysis.accounts.bio_language) ELSE EXCLUDED.bio_language END,
					profile_version = EXCLUDED.profile_version, updated_at = now()
				WHERE analysis.accounts.profile_version IS NULL OR EXCLUDED.profile_version >= analysis.accounts.profile_version
				RETURNING account_id`,
				p.ID, p.Platform, nilIfEmpty(p.Handle), nilIfEmpty(p.DisplayName), nilIfEmpty(p.URL), nilIfEmpty(p.Bio),
				nilIfEmpty(p.BioLanguage), p.Version, p.Partial)
		}
		br := tx.SendBatch(ctx, b)
		for range b.Len() {
			var id string
			err := br.QueryRow().Scan(&id)
			switch {
			case err == nil:
				written = append(written, id)
			case errors.Is(err, pgx.ErrNoRows): // an older observation than the stored one
			default:
				_ = br.Close()
				return err
			}
		}
		if err := br.Close(); err != nil {
			return err
		}
		if len(written) == 0 {
			return nil
		}
		_, err = tx.Exec(ctx, `UPDATE analysis.candidates SET dirty = true
			WHERE NOT dirty AND (account_id = ANY($1) OR resolved_account_id = ANY($1))`, written)
		return err
	})
	return len(written), err
}

// UpsertCandidates stores discovery's candidates, the latest record per key
// (records of one key arrive in order), and marks a new or changed one to
// be scored. It returns how many were new or changed.
func (s *Store) UpsertCandidates(ctx context.Context, cs []core.Candidate) (int, error) {
	if len(cs) == 0 {
		return 0, nil
	}
	latest := map[string]core.Candidate{}
	for _, c := range cs {
		latest[c.Key] = c // the later record of a key wins
	}
	keys := make([]string, 0, len(latest))
	for k := range latest {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	n := 0
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		// Nor is an erased account a candidate again (D-098), found by its
		// ID or, on Facebook, by its handle.
		handle := func(c core.Candidate) string {
			if c.TargetPlatform != "fb" {
				return ""
			}
			return handleID(contracts.FacebookHandleSHA256(c.Handle))
		}
		ids := make([]string, 0, 2*len(keys))
		for _, k := range keys {
			ids = append(ids, latest[k].AccountID, handle(latest[k]))
		}
		sup, err := s.suppressions(ctx, tx, ids)
		if err != nil {
			return err
		}
		b := &pgx.Batch{}
		for _, k := range keys {
			c := latest[k]
			_, erased := sup[c.AccountID]
			if _, named := sup[handle(c)]; named && !erased {
				pages, err := pagesOf(ctx, tx, []string{c.AccountID})
				if err != nil {
					return err
				}
				erased = !pages[c.AccountID]
			}
			if erased {
				s.countReplaced("candidates", 1)
				continue
			}
			var found *time.Time
			if !c.FoundAt.IsZero() {
				found = &c.FoundAt
			}
			b.Queue(`INSERT INTO analysis.candidates (candidate_key, target_platform, account_id, handle, event_id, found_at, record)
				VALUES ($1, $2, $3, $4, $5, $6, $7)
				ON CONFLICT (candidate_key) DO UPDATE SET target_platform = EXCLUDED.target_platform,
					account_id = EXCLUDED.account_id, handle = EXCLUDED.handle, event_id = EXCLUDED.event_id,
					found_at = EXCLUDED.found_at, record = EXCLUDED.record, received_at = now(), dirty = true
				WHERE analysis.candidates.event_id IS DISTINCT FROM EXCLUDED.event_id
				   OR analysis.candidates.record IS DISTINCT FROM EXCLUDED.record`,
				k, c.TargetPlatform, nilIfEmpty(c.AccountID), nilIfEmpty(c.Handle), c.EventID, found, c.Record)
		}
		br := tx.SendBatch(ctx, b)
		for range b.Len() {
			tag, err := br.Exec()
			if err != nil {
				_ = br.Close()
				return err
			}
			n += int(tag.RowsAffected())
		}
		return br.Close()
	})
	return n, err
}

// CandidatesPending is the number of candidates waiting to be scored.
func (s *Store) CandidatesPending(ctx context.Context) (int64, error) {
	var n int64
	err := s.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.candidates WHERE dirty`).Scan(&n)
	return n, err
}

// KeywordTerm is a spelling the candidate scores look for: a listed
// keyword, or one of its current variants (VariantID set).
type KeywordTerm struct {
	KeywordID string
	Spelling  string
	VariantID string
	Ambiguous bool
	// Everyday: a variant the collectors were told is an everyday word,
	// whatever the model said (analysis.keywords.discover.everyday). The
	// comments that name a client's brand don't take it into account: what is
	// read is the owner's decision (D-093).
	Everyday bool
}

// CandidateKeywords returns the listed keywords and their current variants.
func (s *Store) CandidateKeywords(ctx context.Context) ([]KeywordTerm, error) {
	rows, err := s.DB.Query(ctx, `SELECT keyword_id, keyword, '', false, false FROM analysis.keywords WHERE listed
		UNION ALL
		SELECT v.keyword_id, v.spelling, v.variant_id, v.ambiguous, v.everyday_out FROM analysis.keyword_variants v
		JOIN analysis.keywords k ON k.keyword_id = v.keyword_id WHERE k.listed AND v.last_version = k.version
		ORDER BY 1, 3`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (KeywordTerm, error) {
		var t KeywordTerm
		err := r.Scan(&t.KeywordID, &t.Spelling, &t.VariantID, &t.Ambiguous, &t.Everyday)
		return t, err
	})
}

// CandidateInput is what a candidate's score reads: the record, the
// account found for it with its profile, and its analysed posts.
type CandidateInput struct {
	Key       string
	Candidate *discoveryv1.Candidate
	// AccountID: the account found in analysis.accounts (by the record's
	// ID, else by handle on the target platform); "" when none.
	AccountID string
	Handle    string
	Name      string
	URL       string
	Bio       string
	// Posts: the account's analysed posts, newest first
	// (analysis.candidates.posts_window and posts_limit).
	Posts []PostSignal
}

// PostSignal is one analysed post of a candidate's account: the registry
// entities its current analysis mentions, and its topics.
type PostSignal struct {
	EntityIDs []string
	Topics    []string
}

// CandidateRun counts one scoring pass.
type CandidateRun struct {
	Scored, Published, Unchanged, Undecodable int
}

// ScoreCandidates scores up to limit candidates: those marked (a new
// record or profile) first, then those not scored for rescore. score turns
// each input into a score (without event ID, time, version or provenance)
// and the hash of what it read and found. A score whose hash differs from
// the candidate's last one is stored, with the next version, and goes out
// on analysis.candidate_score.v1 keyed as the candidate record; the same
// hash only counts as checked.
func (s *Store) ScoreCandidates(ctx context.Context, limit int, rescore, postsWindow time.Duration, postsLimit int,
	score func(CandidateInput) (*analysisv1.CandidateScore, []byte)) (CandidateRun, error) {
	var run CandidateRun
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		type row struct {
			key, platform, accountID, handle string
			record, hash                     []byte
			next                             int // the version of its next score
		}
		var todo []row
		scan := func(sql string, args ...any) error {
			rows, err := tx.Query(ctx, sql, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var r row
				var acc, handle *string
				if err := rows.Scan(&r.key, &r.platform, &acc, &handle, &r.record, &r.next, &r.hash); err != nil {
					return err
				}
				r.accountID, r.handle = deref(acc), deref(handle)
				todo = append(todo, r)
			}
			return rows.Err()
		}
		const cols = `candidate_key, target_platform, account_id, handle, record, analysis.next_version(version), score_hash`
		if err := scan(`SELECT `+cols+` FROM analysis.candidates WHERE dirty
			ORDER BY checked_at NULLS FIRST, candidate_key LIMIT $1 FOR UPDATE SKIP LOCKED`, limit); err != nil {
			return err
		}
		if room := limit - len(todo); room > 0 {
			if err := scan(`SELECT `+cols+` FROM analysis.candidates WHERE NOT dirty AND checked_at < now() - make_interval(secs => $2)
				ORDER BY checked_at, candidate_key LIMIT $1 FOR UPDATE SKIP LOCKED`, room, rescore.Seconds()); err != nil {
				return err
			}
		}
		for _, r := range todo {
			var m discoveryv1.Candidate
			if err := proto.Unmarshal(r.record, &m); err != nil {
				// Stored by ingest from a record it decoded: not expected.
				slog.Error("analysis: stored candidate undecodable; skipped", "err", err)
				run.Undecodable++
				if _, err := tx.Exec(ctx, `UPDATE analysis.candidates SET dirty = false, checked_at = now() WHERE candidate_key = $1`, r.key); err != nil {
					return err
				}
				continue
			}
			in := CandidateInput{Key: r.key, Candidate: &m, Handle: m.GetAccount().GetHandle(),
				Name: m.GetAccount().GetDisplayName(), URL: m.GetAccount().GetUrl()}
			if err := candidateAccount(ctx, tx, &in, r.accountID, adapter.PlatformName(r.platform), r.handle); err != nil {
				return err
			}
			if in.AccountID != "" && postsLimit > 0 {
				posts, err := candidatePosts(ctx, tx, in.AccountID, postsWindow, postsLimit)
				if err != nil {
					return err
				}
				in.Posts = posts
			}
			sc, hash := score(in)
			run.Scored++
			if sc == nil || bytes.Equal(hash, r.hash) {
				run.Unchanged++
				if _, err := tx.Exec(ctx, `UPDATE analysis.candidates SET dirty = false, checked_at = now(), resolved_account_id = $2
					WHERE candidate_key = $1`, r.key, nilIfEmpty(in.AccountID)); err != nil {
					return err
				}
				continue
			}
			if err := publishCandidateScore(ctx, tx, r.key, r.next, &m, in.AccountID, sc, hash); err != nil {
				return err
			}
			run.Published++
		}
		return nil
	})
	return run, err
}

// candidateAccount finds the candidate's account in analysis.accounts, by
// its ID, else by its handle on its platform, and fills its names and bio
// where it has them (the record's own names are kept where it does not).
func candidateAccount(ctx context.Context, tx pgx.Tx, in *CandidateInput, id, platform, handle string) error {
	var q string
	var args []any
	switch {
	case id != "":
		q, args = `SELECT account_id, handle, display_name, url, bio FROM analysis.accounts WHERE account_id = $1`, []any{id}
	case handle != "":
		q, args = `SELECT account_id, handle, display_name, url, bio FROM analysis.accounts
			WHERE platform = $1 AND lower(handle) = lower($2) AND handle IS NOT NULL
			ORDER BY updated_at DESC, account_id LIMIT 1`, []any{platform, handle}
	default:
		return nil
	}
	var acc string
	var h, name, url, bio *string
	if err := tx.QueryRow(ctx, q, args...).Scan(&acc, &h, &name, &url, &bio); errors.Is(err, pgx.ErrNoRows) {
		in.AccountID = id
		return nil
	} else if err != nil {
		return err
	}
	in.AccountID = acc
	in.Handle = firstNonEmptyStr(deref(h), in.Handle)
	in.Name = firstNonEmptyStr(deref(name), in.Name)
	in.URL = firstNonEmptyStr(deref(url), in.URL)
	in.Bio = deref(bio)
	return nil
}

// candidatePosts returns the account's analysed posts within window,
// newest first, at most limit: each one's linked entities and topics.
func candidatePosts(ctx context.Context, tx pgx.Tx, accountID string, window time.Duration, limit int) ([]PostSignal, error) {
	rows, err := tx.Query(ctx, `SELECT coalesce(a.topics, '{}'), ARRAY(SELECT DISTINCT m.entity_id FROM analysis.entity_mentions m
			WHERE m.created_at = a.created_at AND m.content_id = a.content_id AND m.version = a.version AND m.entity_id IS NOT NULL
			ORDER BY 1)
		FROM analysis.analyses a
		WHERE a.is_current AND a.source_id = $1 AND a.kind = 'post' AND a.created_at > now() - make_interval(secs => $2)
		ORDER BY a.created_at DESC, a.content_id LIMIT $3`, accountID, window.Seconds(), limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (PostSignal, error) {
		var p PostSignal
		err := r.Scan(&p.Topics, &p.EntityIDs)
		return p, err
	})
}

// publishCandidateScore stores a candidate's new score as version and puts
// it in the outbox, keyed as the candidate record.
func publishCandidateScore(ctx context.Context, tx pgx.Tx, key string, version int, m *discoveryv1.Candidate, accountID string,
	sc *analysisv1.CandidateScore, hash []byte) error {
	now := time.Now().UTC()
	sc.EventId = uuid.Must(uuid.NewV7()).String()
	sc.CandidateEventId = m.GetEventId()
	sc.ScoredAt = timestamppb.New(now)
	sc.Provenance = &analysisv1.Provenance{Producer: Producer, ProducerVersion: ProducerVersion, Route: RouteCandidates,
		Lane: core.LaneBatch, AnalyzedAt: sc.ScoredAt, InputHash: fmt.Sprintf("%x", hash),
		AnalysisVersion: uint32(version), Purpose: "current"} // #nosec G115 -- a candidate's score count
	tm, err := json.Marshal(topicMatchRows(sc.GetTopicMatches()))
	if err != nil {
		return err
	}
	rel := sc.GetRelevance()
	// No inputs: an account known by its ID only, without evidence.
	if _, err := tx.Exec(ctx, `INSERT INTO analysis.candidate_scores (candidate_key, version, event_id, candidate_event_id, account_id,
			score, band, matched_keyword_ids, matched_rules, matched_entity_ids, topics, topic_matches, inputs, score_hash, scored_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, coalesce($13::text[], '{}'), $14, $15)`,
		key, version, sc.EventId, sc.CandidateEventId, nilIfEmpty(accountID), rel.GetScore(), sc.GetBand(),
		nilIfNone(rel.GetMatchedKeywordIds()), nilIfNone(rel.GetMatchedRules()), nilIfNone(sc.GetMatchedEntityIds()),
		nilIfNone(sc.GetTopics()), tm, sc.GetInputs(), hash, now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE analysis.candidates SET dirty = false, checked_at = now(), resolved_account_id = $2,
			version = $3, score_hash = $4
		WHERE candidate_key = $1`, key, nilIfEmpty(accountID), version, hash); err != nil {
		return err
	}
	return outbox(ctx, tx, topics.AnalysisCandidateScore, key, sc)
}

type topicMatchRow struct {
	TopicID   string  `json:"topic_id"`
	Score     float32 `json:"score"`
	MatchedBy string  `json:"matched_by"`
}

func topicMatchRows(ts []*analysisv1.TopicMatch) []topicMatchRow {
	out := make([]topicMatchRow, 0, len(ts))
	for _, t := range ts {
		out = append(out, topicMatchRow{TopicID: t.GetTopicId(), Score: t.GetScore(), MatchedBy: t.GetMatchedBy()})
	}
	return out
}

// eraseCandidates removes an erased account's candidates and scores, and
// puts a tombstone on analysis.candidate_score.v1 for each published one,
// so the compacted topic forgets it too. It returns how many candidates
// went.
func eraseCandidates(ctx context.Context, tx pgx.Tx, accountID, handleSHA256 string) (int64, error) {
	rows, err := tx.Query(ctx, `DELETE FROM analysis.candidates k WHERE k.account_id = $1 OR k.resolved_account_id = $1
			OR $2 <> '' AND k.target_platform = 'fb' AND `+handleHash("k.handle")+` = $2 AND NOT `+asPage("coalesce(k.resolved_account_id, k.account_id)")+`
		RETURNING k.candidate_key, k.version > 0`, accountID, handleSHA256)
	if err != nil {
		return 0, err
	}
	type gone struct {
		key       string
		published bool
	}
	var keys []gone
	for rows.Next() {
		var g gone
		if err := rows.Scan(&g.key, &g.published); err != nil {
			rows.Close()
			return 0, err
		}
		keys = append(keys, g)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, g := range keys {
		// A score still waiting to be published (with the account's
		// names) goes; one already published gets a tombstone.
		if _, err := tx.Exec(ctx, `DELETE FROM analysis.outbox WHERE topic = $1 AND key = $2`, topics.AnalysisCandidateScore, g.key); err != nil {
			return 0, err
		}
		if !g.published {
			continue
		}
		if _, err := tx.Exec(ctx, `INSERT INTO analysis.outbox (topic, key, type, payload) VALUES ($1, $2, $3, NULL)`,
			topics.AnalysisCandidateScore, g.key, candidateScoreType); err != nil {
			return 0, err
		}
	}
	return int64(len(keys)), nil
}

var candidateScoreType = string(proto.MessageName(&analysisv1.CandidateScore{}))

func firstNonEmptyStr(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}
