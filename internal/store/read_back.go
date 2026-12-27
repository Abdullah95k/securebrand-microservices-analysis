package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// Older comments that are to be read since the share of comments read went up
// (analysis.comments.read_back, docs/design/comments-kept.md): they are looked
// for in ClickHouse, as they have left the database or will.

// ReadBack is how far the search has come for a share and the day it goes back
// to: month by month from the newest, in each by platform and ID.
type ReadBack struct {
	Share    float64
	Since    time.Time // a day
	Month    time.Time // its first day
	Platform string    // its code; "" before the first look
	After    string    // the last ID looked up
	Looked   int64     // comments of the sample found
	Known    int64     // of them, read before (or deleted)
	Missing  int64     // of them, gone from ClickHouse in between
	Read     int64     // of them, handed to the reading
	Done     bool
}

// OpenReadBack gives the search for a share and a day, and begins it with the
// month of now when it is new.
func (s *Store) OpenReadBack(ctx context.Context, share float64, since, now time.Time) (ReadBack, error) {
	b := ReadBack{Share: share, Since: since}
	now = now.UTC()
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.comment_read_back (share, since, month) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
		share, since, time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)); err != nil {
		return b, fmt.Errorf("older comments: %w", err)
	}
	if err := s.DB.QueryRow(ctx, `SELECT month, platform, after_id, looked, known, missing, read, done_at IS NOT NULL
		FROM analysis.comment_read_back WHERE share = $1 AND since = $2`, share, since).
		Scan(&b.Month, &b.Platform, &b.After, &b.Looked, &b.Known, &b.Missing, &b.Read, &b.Done); err != nil {
		return b, fmt.Errorf("older comments: %w", err)
	}
	return b, nil
}

// SaveReadBack keeps how far a search has come.
func (s *Store) SaveReadBack(ctx context.Context, b ReadBack) error {
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.comment_read_back SET month = $3, platform = $4, after_id = $5, looked = $6, known = $7, missing = $8,
			read = $9, done_at = CASE WHEN $10 THEN coalesce(done_at, now()) END WHERE share = $1 AND since = $2`,
		b.Share, b.Since, b.Month, b.Platform, b.After, b.Looked, b.Known, b.Missing, b.Read, b.Done); err != nil {
		return fmt.Errorf("older comments: %w", err)
	}
	return nil
}

// CommentsWait says whether at least n comments wait for their reading.
func (s *Store) CommentsWait(ctx context.Context, n int) (bool, error) {
	var full bool
	err := s.DB.QueryRow(ctx, `SELECT count(*) >= $2 FROM (SELECT 1 FROM analysis.analysis_queue WHERE route = $1 LIMIT $2) q`, core.RouteComment, n).Scan(&full)
	if err != nil {
		return false, fmt.Errorf("older comments: %w", err)
	}
	return full, nil
}

// NotRead takes those out of ids that were read, as far as this database knows
// it: they are here, or have left and are remembered. Deleted ones go too.
func (s *Store) NotRead(ctx context.Context, ids []string) (out []string, err error) {
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := holdsByIndex(ctx, tx); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT u.id FROM unnest($1::text[]) WITH ORDINALITY AS u(id, n)
			WHERE NOT EXISTS (SELECT 1 FROM analysis.content_index i WHERE i.content_id = u.id)
				AND NOT EXISTS (SELECT 1 FROM analysis.comment_ranks r WHERE r.content_id = u.id AND r.score < 0)
				AND NOT EXISTS (SELECT 1 FROM analysis.comment_holds h WHERE h.content_id = u.id AND h.status <> 'visible')
			ORDER BY u.n`, ids)
		if err != nil {
			return err
		}
		if ids, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return err
		}
		out, err = notRead(ctx, tx, ids)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("older comments: %w", err)
	}
	return out, nil
}
