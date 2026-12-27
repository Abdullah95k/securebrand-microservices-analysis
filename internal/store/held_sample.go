package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// HeldComment is a comment set aside, with the time its record was last
// written here.
type HeldComment struct {
	Item  *core.Item
	Since time.Time
}

// SomeHeld gives about n comments set aside, taken from everywhere in the
// table, and each of the newest published before each of the ages. Read-only.
func (s *Store) SomeHeld(ctx context.Context, n int, ages []time.Duration, each int) ([]HeldComment, error) {
	seconds := make([]float64, len(ages))
	for i, a := range ages {
		seconds[i] = a.Seconds()
	}
	var out []HeldComment
	err := pgx.BeginTxFunc(ctx, s.DB, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		// Pages holding about 20 times the rows wanted, so they don't all
		// come from a few minutes.
		var percent float64
		if err := tx.QueryRow(ctx, `SELECT CASE WHEN sum(reltuples) > 0 THEN least(100, 2000.0 * $1::int / sum(reltuples)) ELSE 100 END::float8
			FROM pg_class WHERE reltuples > 0 AND (oid = 'analysis.comment_holds'::regclass AND relkind = 'r'
				OR oid IN (SELECT relid FROM pg_partition_tree('analysis.comment_holds') WHERE isleaf))`, n).Scan(&percent); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `WITH picked AS (
				(SELECT content_id FROM analysis.comment_holds TABLESAMPLE SYSTEM ($1) ORDER BY random() LIMIT $2)
				UNION
				SELECT x.content_id FROM unnest($3::float8[]) AS a(s) CROSS JOIN LATERAL (
					SELECT content_id FROM analysis.comment_holds WHERE created_at <= now() - a.s * interval '1 second'
					ORDER BY created_at DESC LIMIT $4) x)
			SELECT `+heldItem+`, h.updated_at FROM picked JOIN analysis.comment_holds h USING (content_id) ORDER BY h.platform, h.content_id`,
			percent, n, seconds, each)
		if err != nil {
			return err
		}
		var rec []byte
		var since time.Time
		_, err = pgx.ForEachRow(rows, []any{&rec, &since}, func() error {
			it, err := readHold(rec)
			if err != nil {
				return err
			}
			out = append(out, HeldComment{Item: it, Since: since})
			return nil
		})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("held comments: %w", err)
	}
	return out, nil
}
