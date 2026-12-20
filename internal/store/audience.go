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
// isn't counted twice.

// AudienceStats counts an ingest batch's comment records for the network:
// counted (a row added), repeated (counted before) and old (published
// before analysis.audience.keep_days).
type AudienceStats struct {
	Counted, Repeated, Old int
}

type audienceEdge struct {
	key              int64
	day              string
	owner, commenter string
}

// commentKey is a comment ID's 64-bit key. Two IDs sharing one count as one
// comment: among 255 million comments, the chance that any two do is
// about one in 500.
func commentKey(id string) int64 {
	h := sha256.Sum256([]byte(id))
	return int64(binary.BigEndian.Uint64(h[:8]))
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
	return audienceEdge{key: commentKey(it.ContentID), day: day, owner: it.SourceID, commenter: it.AuthorID}, false, true
}

// audienceCutoff is the first Iraq day whose comments are kept as rows.
func audienceCutoff(now time.Time, loc *time.Location, keepDays int) string {
	return now.In(loc).AddDate(0, 0, -keepDays).Format(time.DateOnly)
}

// insertAudienceEdges numbers the accounts and adds the comments' rows,
// reporting how many were new.
func insertAudienceEdges(ctx context.Context, tx pgx.Tx, edges []audienceEdge) (int, error) {
	seen := map[string]bool{}
	ids := make([]string, 0, 2*len(edges))
	keys := make([]int64, len(edges))
	days := make([]string, len(edges))
	owners := make([]string, len(edges))
	commenters := make([]string, len(edges))
	for i, e := range edges {
		for _, id := range []string{e.owner, e.commenter} {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
		keys[i], days[i], owners[i], commenters[i] = e.key, e.day, e.owner, e.commenter
	}
	// In ID order, so two batches lock the same accounts in the same
	// order. Only missing accounts are inserted: a conflict would use up a
	// number all the same.
	sort.Strings(ids)
	if _, err := tx.Exec(ctx, `INSERT INTO analysis.account_numbers (account_id)
		SELECT x FROM unnest($1::text[]) x WHERE NOT EXISTS (SELECT 1 FROM analysis.account_numbers n WHERE n.account_id = x)
		ORDER BY x ON CONFLICT (account_id) DO NOTHING`, ids); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `INSERT INTO analysis.audience_comments (comment_key, day, owner, commenter)
		SELECT c.k, c.d::date, o.num, a.num FROM unnest($1::bigint[], $2::text[], $3::text[], $4::text[]) AS c(k, d, o, a)
		JOIN analysis.account_numbers o ON o.account_id = c.o
		JOIN analysis.account_numbers a ON a.account_id = c.a
		ON CONFLICT (comment_key) DO NOTHING`, keys, days, owners, commenters)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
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
				RETURNING owner, day, commenter),
			totals AS (
				INSERT INTO analysis.audience_monthly (owner, month, commenter, comments)
				SELECT owner, date_trunc('month', day)::date, commenter, count(*) FROM moved GROUP BY 1, 2, 3
				ON CONFLICT (owner, month, commenter) DO UPDATE SET comments = analysis.audience_monthly.comments + EXCLUDED.comments)
			SELECT count(*) FROM moved`, cutoff, batch).Scan(&moved)
	})
	return moved, err
}

// AudienceSize is what the comment network holds, counts only: rows
// (Postgres's estimates, refreshed as it analyses the tables) and bytes on
// disk, indexes included.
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
				+ pg_total_relation_size('analysis.account_numbers')`).
		Scan(&z.CommentRows, &z.MonthlyRows, &z.Accounts, &z.Bytes)
	return z, err
}

// eraseAudience deletes an erased account's place in the network: the
// comments on its posts, its own comments, their monthly totals and its
// number (D-098).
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
	} {
		tag, err := tx.Exec(ctx, q, num)
		if err != nil {
			return n, err
		}
		n += tag.RowsAffected()
	}
	return n, nil
}
