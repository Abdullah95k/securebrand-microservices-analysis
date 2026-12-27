package store

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// Who comments on whose posts (owner D-101, L5a; docs/master/location-plan.md
// section 5). Every comment record, stored and read or not, gives one row:
// the post's account, the commenter and the Iraq day it was published. A
// comment read again counts once (its ID's hash is the key). Rows older
// than AudienceKeepDays roll into monthly totals; a comment published
// before that is not counted, so one read again after its row rolled up
// isn't counted twice. A Facebook commenter is the number, else the handle
// (personOf); the audience mix leaves out the codes when it counts people.

// AudienceStats counts an ingest batch's comment records for the network:
// counted (a row added), repeated (counted before) and old (published
// before analysis.audience.keep_days). With the detector on (D-101 L2b),
// filled: rows counted before without a label that got one.
type AudienceStats struct {
	Counted, Repeated, Old, Filled int
}

type audienceEdge struct {
	key              int64
	day              string
	owner, commenter string
	lang             int16 // -1: not labelled
}

// commentKey is a comment ID's 64-bit key. Two IDs sharing one count as one
// comment: among 255 million comments, the chance that any two do is
// about one in 500.
func commentKey(id string) int64 {
	h := sha256.Sum256([]byte(id))
	return int64(binary.BigEndian.Uint64(h[:8]))
}

// cameBefore gives the comments among ids that have a row in the comment
// network: they came here before, within keep_days.
func cameBefore(ctx context.Context, tx pgx.Tx, ids []string) ([]string, error) {
	keys := make([]int64, len(ids))
	for i, id := range ids {
		keys[i] = commentKey(id)
	}
	rows, err := tx.Query(ctx, `SELECT u.id FROM unnest($1::text[], $2::bigint[]) AS u(id, key)
		JOIN analysis.audience_comments c ON c.comment_key = u.key`, ids, keys)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// audienceEdgeOf gives a comment's row: a comment or reply whose author and
// post's account are known, other than the account itself and no erased
// account's replacement. The day is when it was published, else when it
// was read; old is a day before keep_days.
func (s *Store) audienceEdgeOf(it *core.Item, now time.Time) (e audienceEdge, old, ok bool) {
	if it.Kind == core.KindPost || it.AuthorID == "" || it.SourceID == "" || it.AuthorID == it.SourceID ||
		core.IsReplacementID(it.AuthorID) || core.IsReplacementID(it.SourceID) {
		return e, false, false
	}
	at := it.CreatedAt
	if at.IsZero() {
		at = it.ObservedAt
	}
	if at.IsZero() || at.After(now) {
		at = now
	}
	day := at.In(s.Loc).Format(time.DateOnly)
	if day < audienceCutoff(now, s.Loc, s.AudienceKeepDays) {
		return e, true, true
	}
	e = audienceEdge{key: commentKey(it.ContentID), day: day, owner: it.SourceID, commenter: it.AuthorID, lang: -1}
	if person := personOf(it); person != "" {
		e.commenter = person // a code without a handle stays: a comment, not a person
	}
	if s.DialectLabel != nil {
		e.lang = s.DialectLabel(it.Text)
	}
	return e, false, true
}

// audienceCutoff is the first Iraq day whose comments are kept as rows.
func audienceCutoff(now time.Time, loc *time.Location, keepDays int) string {
	return now.In(loc).AddDate(0, 0, -keepDays).Format(time.DateOnly)
}

// noteAudienceSince records, once, when the comment network started
// recording (analysis.audience_since), for the client sources report's
// days covered. It runs outside the batch's transaction and at most once
// per process; a failure is tried again with the next batch.
func (s *Store) noteAudienceSince(ctx context.Context) {
	if s.audienceSince.Load() {
		return
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.audience_since DEFAULT VALUES ON CONFLICT DO NOTHING`); err == nil {
		s.audienceSince.Store(true)
	}
}

// insertAudienceEdges numbers the accounts and adds the comments' rows,
// reporting how many were new, and how many rows counted before without a
// label got one.
func insertAudienceEdges(ctx context.Context, tx pgx.Tx, edges []audienceEdge) (added, filled int, err error) {
	// One row per comment, in key order, so two batches lock the same rows
	// in the same order; of a comment twice, a labelled reading first.
	edges = append([]audienceEdge(nil), edges...)
	sort.SliceStable(edges, func(i, j int) bool {
		if edges[i].key != edges[j].key {
			return edges[i].key < edges[j].key
		}
		return edges[i].lang >= 0 && edges[j].lang < 0
	})
	seen := map[string]bool{}
	ids := make([]string, 0, 2*len(edges))
	keys := make([]int64, 0, len(edges))
	days := make([]string, 0, len(edges))
	owners := make([]string, 0, len(edges))
	commenters := make([]string, 0, len(edges))
	langs := make([]int16, 0, len(edges))
	for i, e := range edges {
		if i > 0 && e.key == edges[i-1].key {
			continue
		}
		for _, id := range []string{e.owner, e.commenter} {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
		keys, days, owners, commenters, langs = append(keys, e.key), append(days, e.day), append(owners, e.owner),
			append(commenters, e.commenter), append(langs, e.lang)
	}
	// In ID order, so two batches lock the same accounts in the same
	// order. Only missing accounts are inserted: a conflict would use up a
	// number all the same.
	sort.Strings(ids)
	if _, err := tx.Exec(ctx, `INSERT INTO analysis.account_numbers (account_id)
		SELECT x FROM unnest($1::text[]) x WHERE NOT EXISTS (SELECT 1 FROM analysis.account_numbers n WHERE n.account_id = x)
		ORDER BY x ON CONFLICT (account_id) DO NOTHING`, ids); err != nil {
		return 0, 0, err
	}
	// A comment counted before keeps its row; one without a label gets
	// this reading's (xmax is 0 on a row just inserted).
	err = tx.QueryRow(ctx, `WITH up AS (
			INSERT INTO analysis.audience_comments (comment_key, day, owner, commenter, lang)
			SELECT c.k, c.d::date, o.num, a.num, nullif(c.l, -1)
			FROM unnest($1::bigint[], $2::text[], $3::text[], $4::text[], $5::smallint[]) WITH ORDINALITY AS c(k, d, o, a, l, i)
			JOIN analysis.account_numbers o ON o.account_id = c.o
			JOIN analysis.account_numbers a ON a.account_id = c.a
			ORDER BY c.i
			ON CONFLICT (comment_key) DO UPDATE SET lang = EXCLUDED.lang
				WHERE analysis.audience_comments.lang IS NULL AND EXCLUDED.lang IS NOT NULL
			RETURNING xmax = 0 AS added)
		SELECT count(*) FILTER (WHERE added), count(*) FILTER (WHERE NOT added) FROM up`,
		keys, days, owners, commenters, langs).Scan(&added, &filled)
	return added, filled, err
}

// RollupAudience moves the comments' rows older than keep days into the
// monthly totals, up to batch rows a call, one pod at a time (an advisory
// lock). It gives the rows moved.
func (s *Store) RollupAudience(ctx context.Context, keepDays, batch int) (int, error) {
	cutoff := audienceCutoff(time.Now(), s.Loc, keepDays)
	var moved int
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtext('analysis.audience_rollup'))`).Scan(&ok); err != nil || !ok {
			return err
		}
		return tx.QueryRow(ctx, `WITH moved AS (
				DELETE FROM analysis.audience_comments WHERE comment_key IN (
					SELECT comment_key FROM analysis.audience_comments WHERE day < $1::date LIMIT $2)
				RETURNING owner, day, commenter, lang),
			totals AS (
				INSERT INTO analysis.audience_monthly (owner, month, commenter, comments)
				SELECT owner, date_trunc('month', day)::date, commenter, count(*) FROM moved GROUP BY 1, 2, 3
				ON CONFLICT (owner, month, commenter) DO UPDATE SET comments = analysis.audience_monthly.comments + EXCLUDED.comments),
			labels AS (
				INSERT INTO analysis.audience_languages_monthly (commenter, month, lang, comments)
				SELECT commenter, date_trunc('month', day)::date, lang, count(*) FROM moved WHERE lang IS NOT NULL GROUP BY 1, 2, 3
				ON CONFLICT (commenter, month, lang) DO UPDATE SET comments = analysis.audience_languages_monthly.comments + EXCLUDED.comments)
			SELECT count(*) FROM moved`, cutoff, batch).Scan(&moved)
	})
	return moved, err
}

// AudienceSize is what the comment network holds, counts only: rows
// (Postgres's estimates, refreshed as it analyses the tables) and bytes on
// disk, indexes included (the monthly labels too).
type AudienceSize struct {
	CommentRows, MonthlyRows, Accounts int64
	Bytes                              int64
}

// AudienceSizes reads the network's size.
func (s *Store) AudienceSizes(ctx context.Context) (AudienceSize, error) {
	var z AudienceSize
	err := s.DB.QueryRow(ctx, `SELECT
			greatest((SELECT reltuples FROM pg_class WHERE oid = 'analysis.audience_comments'::regclass), 0)::bigint,
			greatest((SELECT reltuples FROM pg_class WHERE oid = 'analysis.audience_monthly'::regclass), 0)::bigint,
			greatest((SELECT reltuples FROM pg_class WHERE oid = 'analysis.account_numbers'::regclass), 0)::bigint,
			pg_total_relation_size('analysis.audience_comments') + pg_total_relation_size('analysis.audience_monthly')
				+ pg_total_relation_size('analysis.account_numbers') + pg_total_relation_size('analysis.audience_languages_monthly')`).
		Scan(&z.CommentRows, &z.MonthlyRows, &z.Accounts, &z.Bytes)
	return z, err
}

// eraseAudience deletes an erased account's place in the network: the
// comments on its posts, its own comments, their monthly totals and its
// number, and its comments' monthly labels (D-098).
func eraseAudience(ctx context.Context, tx pgx.Tx, id string) (int64, error) {
	var num int32
	err := tx.QueryRow(ctx, `DELETE FROM analysis.account_numbers WHERE account_id = $1 RETURNING num`, id).Scan(&num)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var n int64
	for _, q := range []string{
		`DELETE FROM analysis.audience_comments WHERE owner = $1`,
		`DELETE FROM analysis.audience_comments WHERE commenter = $1`,
		`DELETE FROM analysis.audience_monthly WHERE owner = $1`,
		`DELETE FROM analysis.audience_monthly WHERE commenter = $1`,
		`DELETE FROM analysis.audience_languages_monthly WHERE commenter = $1`,
	} {
		tag, err := tx.Exec(ctx, q, num)
		if err != nil {
			return n, err
		}
		n += tag.RowsAffected()
	}
	return n, nil
}
