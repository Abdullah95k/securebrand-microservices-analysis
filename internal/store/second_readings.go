package store

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// Nothing is judged twice (the owner's D-234, 2 January 2027). Old posts that
// were read, and wait to be read again because their text changed since (such as
// videos whose description came after their title), leave the list: only their
// entries go. The posts, and what was read, stay.

// SecondReadings are the posts of a platform that wait and were read already.
type SecondReadings struct {
	Platform string // its code, as the IDs begin
	// Waiting are all its posts on the list, Read those of them with a reading.
	Waiting, Read int64
	// Old are those of Read that DropSecondReadings takes off the list.
	Old int64
}

// secondReading is that a post's entry q (its index row i) is for reading an old
// post once more, for its changed text alone, and nobody works on it: no
// request or claim carries it, and it has no other entry.
var secondReading = fmt.Sprintf(`(q.reason = 'edit' AND q.priority = %d AND q.request_id IS NULL AND (q.lease_until IS NULL OR q.lease_until < now())
	AND NOT EXISTS (SELECT 1 FROM analysis.analysis_queue o WHERE o.content_id = q.content_id AND o.route <> q.route)
	AND i.state = 'queued' AND `+wasRead+`)`, core.PriorityHistory)

const (
	// postEntry is that an entry q is a post's.
	postEntry = `q.route = ANY(` + postRoutes + `) AND (q.thread_id IS NULL OR q.thread_id = q.content_id) AND split_part(q.content_id, ':', 2) = 'post'`
	// wasRead is that a post (its index row i) has a reading that counts.
	wasRead = `i.analyzed_hash IS NOT NULL AND EXISTS (SELECT 1 FROM analysis.analyses a WHERE a.created_at = i.created_at AND a.content_id = i.content_id AND a.is_current)`
)

// SecondReadings counts them by platform; it changes nothing.
func (s *Store) SecondReadings(ctx context.Context) ([]SecondReadings, error) {
	rows, err := s.DB.Query(ctx, `SELECT split_part(q.content_id, ':', 1), count(DISTINCT q.content_id), count(DISTINCT q.content_id) FILTER (WHERE `+wasRead+`),
			count(DISTINCT q.content_id) FILTER (WHERE `+secondReading+`)
		FROM analysis.analysis_queue q JOIN analysis.content_index i ON i.content_id = q.content_id
		WHERE `+postEntry+` GROUP BY 1 ORDER BY 1`)
	if err != nil {
		return nil, fmt.Errorf("second readings: %w", err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[SecondReadings])
	if err != nil {
		return nil, fmt.Errorf("second readings: %w", err)
	}
	return out, nil
}

// DropSecondReadings takes the old posts of a platform that were read already
// off the list, size at a time with a pause in between, and says how many. Each
// is looked at again then: whoever works on one keeps it.
func (s *Store) DropSecondReadings(ctx context.Context, platform string, size int, pause time.Duration) (dropped int64, err error) {
	rows, err := s.DB.Query(ctx, `SELECT q.content_id FROM analysis.analysis_queue q JOIN analysis.content_index i ON i.content_id = q.content_id
		WHERE `+postEntry+` AND split_part(q.content_id, ':', 1) = $1 AND `+secondReading, platform)
	if err != nil {
		return 0, fmt.Errorf("second readings: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, fmt.Errorf("second readings: %w", err)
	}
	slices.Sort(ids)
	for part := range slices.Chunk(ids, size) {
		if dropped > 0 {
			select {
			case <-ctx.Done():
				return dropped, ctx.Err()
			case <-time.After(pause):
			}
		}
		var n int64
		err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, byIndexOnly); err != nil {
				return err
			}
			rows, err := tx.Query(ctx, `SELECT i.content_id FROM unnest($1::text[]) AS k(id)
				JOIN analysis.content_index i ON i.content_id = k.id
				JOIN analysis.analysis_queue q ON q.content_id = k.id AND `+postEntry+`
				WHERE `+secondReading+` ORDER BY i.content_id FOR UPDATE OF i, q SKIP LOCKED`, part)
			if err != nil {
				return err
			}
			free, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil || len(free) == 0 {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE analysis.content_index SET state = 'analyzed', updated_at = now() WHERE content_id = ANY($1)`, free); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `DELETE FROM analysis.analysis_queue WHERE content_id = ANY($1)`, free)
			n = tag.RowsAffected()
			return err
		})
		if err != nil {
			return dropped, fmt.Errorf("second readings: %w", err)
		}
		dropped += n
	}
	return dropped, nil
}
