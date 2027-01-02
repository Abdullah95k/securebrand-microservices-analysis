package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// The set's older comments that aren't here (analysis.comments.full.fetch): they
// were set aside and have left for ClickHouse before their page joined the set,
// or came before this database did. They are looked for there, once for each
// account and post of the set, and go straight into the queue, in the place only
// the set's own money pays.

// FullFetch is how far such a search has come: month by month from the newest,
// in each by platform and ID.
type FullFetch struct {
	ID       int64
	Keys     []string // the accounts and posts it is for that are still in the set
	Since    time.Time
	Month    time.Time // its first day
	Platform string    // its code; "" before the first look
	After    string    // the last ID looked up
	Looked   int64     // comments found
	Known    int64     // of them, read before (or deleted)
	Missing  int64     // of them, gone from ClickHouse in between
	Read     int64     // of them, put in the queue
	Done     bool
}

// OpenFullFetch gives the search under way, or begins one, for comments
// published since then, for all that were looked through here and never searched
// for there; nil when there are none.
func (s *Store) OpenFullFetch(ctx context.Context, since, now time.Time) (f *FullFetch, err error) {
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		// One whose accounts and posts have all left the set is over.
		if _, err := tx.Exec(ctx, `UPDATE analysis.full_read_searches s SET done_at = now(), after_id = ''
			WHERE done_at IS NULL AND NOT EXISTS (SELECT 1 FROM analysis.full_read_from f WHERE f.search_id = s.id)`); err != nil {
			return err
		}
		o := FullFetch{}
		err := tx.QueryRow(ctx, `SELECT id, since, month, platform, after_id, looked, known, missing, read
			FROM analysis.full_read_searches WHERE done_at IS NULL ORDER BY id LIMIT 1`).
			Scan(&o.ID, &o.Since, &o.Month, &o.Platform, &o.After, &o.Looked, &o.Known, &o.Missing, &o.Read)
		if errors.Is(err, pgx.ErrNoRows) {
			now = now.UTC()
			o.Since, o.Month = since, time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
			err = tx.QueryRow(ctx, `INSERT INTO analysis.full_read_searches (since, month)
				SELECT $1, $2 WHERE EXISTS (SELECT 1 FROM analysis.full_read_from WHERE search_id IS NULL) RETURNING id`, o.Since, o.Month).Scan(&o.ID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err == nil {
				_, err = tx.Exec(ctx, `UPDATE analysis.full_read_from SET search_id = $1 WHERE search_id IS NULL`, o.ID)
			}
		}
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT key FROM analysis.full_read_from WHERE search_id = $1 ORDER BY key`, o.ID)
		if err != nil {
			return err
		}
		if o.Keys, err = pgx.CollectRows(rows, pgx.RowTo[string]); err == nil {
			f = &o
		}
		return err
	})
	return f, fullErr("the search in ClickHouse", err)
}

// SaveFullFetch keeps how far a search has come. Once it is done, all comments
// of its accounts and posts that were published since its day are known here.
func (s *Store) SaveFullFetch(ctx context.Context, f *FullFetch) error {
	return fullErr("the search in ClickHouse", pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE analysis.full_read_searches SET month = $2, platform = $3, after_id = $4, looked = $5, known = $6, missing = $7,
				read = $8, done_at = CASE WHEN $9 THEN now() END WHERE id = $1`,
			f.ID, f.Month, f.Platform, f.After, f.Looked, f.Known, f.Missing, f.Read, f.Done); err != nil || !f.Done {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE analysis.full_read_from SET searched_at = now(), since = least(since, $2) WHERE search_id = $1`, f.ID, f.Since)
		return err
	}))
}

// FullRoom is how many of the set's older comments may be fetched now: as many
// as the queue has room for, and none while any waits on the list (ReadFull),
// since those cost no look in ClickHouse.
func (s *Store) FullRoom(ctx context.Context) (int, error) {
	var listed bool
	if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.full_read_waiting)`).Scan(&listed); err != nil || listed {
		return 0, fullErr("the room in the queue", err)
	}
	room, err := fullRoom(ctx, s.DB)
	return room, fullErr("the room in the queue", err)
}

// fullRoom is how many more of the set's old comments the queue takes.
func fullRoom(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (room int, err error) {
	err = db.QueryRow(ctx, `SELECT $1 - count(*) FROM (SELECT 1 FROM analysis.analysis_queue
		WHERE lane = 'batch' AND priority = 3 AND route = $2 AND old_order = $3 AND request_id IS NULL LIMIT $1) q`,
		fullQueueMost, core.RouteComment, core.OldFull).Scan(&room)
	return room, err
}

// fullPlan is plan for a comment that the set's own money pays.
func fullPlan(plan Planner) Planner {
	return func(it *core.Item) Plan {
		pl := plan(it)
		if pl.Read == "" {
			pl.Read = core.ReadHot
		}
		pl.Lane, pl.Priority, pl.Place = core.LaneBatch, core.PriorityHistory, core.OldFull
		return pl
	}
}

// ReadFullFetched stores the set's comments fetched from ClickHouse, in the
// queue for the set's own money.
func (s *Store) ReadFullFetched(ctx context.Context, items []*core.Item, plan Planner) (map[string]map[string]int, error) {
	return s.ReadFetched(ctx, items, core.ReadHot, fullPlan(plan))
}
