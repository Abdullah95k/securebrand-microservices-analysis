package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// CommentsStored says what this database keeps about comments and how much
// of it is used later, counted over a sample of the rows. It decides how long
// a comment set aside has to wait here before its text can be left to the
// platform's ClickHouse.
type CommentsStored struct {
	Held   []HeldSample // by platform
	Ranks  RankSample
	Tables []TableSize // largest first
}

// HeldSample are the held comments of one platform that the sample hit.
type HeldSample struct {
	Platform string
	Rows     int64
	// Liked have a score of at least one: only those can reach a post's top.
	Liked int64
	// Again came with their text once more, over an hour after the first time.
	Again int64
	// Read were read after all. Late counts those by how long before that
	// their text had last come: longer than each of the waits asked about.
	Read int64
	Late []int64
}

// RankSample are the rows of the ranking that the sample hit.
type RankSample struct {
	Rows, Liked int64
	// Within counts those with a score that stand among their post's best,
	// for each of the places asked about.
	Within []int64
}

// TableSize is a table with its partitions and indexes. Rows is the
// database's own estimate.
type TableSize struct {
	Name        string
	Rows, Bytes int64
}

// CommentsStored counts over percent of the pages of the two tables. It
// changes nothing and returns counts only.
func (s *Store) CommentsStored(ctx context.Context, percent float64, waits []time.Duration, places []int) (CommentsStored, error) {
	var out CommentsStored
	seconds := make([]float64, len(waits))
	for i, w := range waits {
		seconds[i] = w.Seconds()
	}
	most := 0
	for _, p := range places {
		most = max(most, p)
	}
	err := pgx.BeginTxFunc(ctx, s.DB, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		// read_at is set without touching updated_at, so until then
		// updated_at is when the text last came.
		rows, err := tx.Query(ctx, `WITH h AS MATERIALIZED (
				SELECT h.platform, coalesce(r.score, 0) >= 1 AS liked, h.updated_at > h.held_at + interval '1 hour' AS again,
					h.read_at IS NOT NULL AS read,
					extract(epoch FROM h.read_at - CASE WHEN h.updated_at <= h.read_at THEN h.updated_at ELSE h.held_at END)::float8 AS waited
				FROM analysis.comment_holds h TABLESAMPLE SYSTEM ($1)
				LEFT JOIN analysis.comment_ranks r ON r.content_id = h.content_id)
			SELECT platform, count(*), count(*) FILTER (WHERE liked), count(*) FILTER (WHERE again), count(*) FILTER (WHERE read),
				ARRAY(SELECT (SELECT count(*) FROM h x WHERE x.platform = h.platform AND x.waited > w.s)
					FROM unnest($2::float8[]) WITH ORDINALITY AS w(s, n) ORDER BY w.n)
			FROM h GROUP BY platform ORDER BY count(*) DESC, platform`, percent, seconds)
		if err != nil {
			return fmt.Errorf("held comments: %w", err)
		}
		if out.Held, err = pgx.CollectRows(rows, pgx.RowToStructByPos[HeldSample]); err != nil {
			return fmt.Errorf("held comments: %w", err)
		}
		// A row's place is looked up only as far as the last place asked about.
		if err := tx.QueryRow(ctx, `WITH r AS MATERIALIZED (
				SELECT r.score >= 1 AS liked, CASE WHEN r.score >= 1 THEN 1 + (SELECT count(*) FROM (
					SELECT 1 FROM analysis.comment_ranks b WHERE b.post_id = r.post_id AND b.score >= r.score
						AND (b.score > r.score OR b.content_id < r.content_id) LIMIT $2) x) END AS place
				FROM analysis.comment_ranks r TABLESAMPLE SYSTEM ($1))
			SELECT (SELECT count(*) FROM r), (SELECT count(*) FROM r WHERE liked),
				ARRAY(SELECT (SELECT count(*) FROM r WHERE r.place <= p.p) FROM unnest($3::int[]) WITH ORDINALITY AS p(p, n) ORDER BY p.n)`,
			percent, most, places).Scan(&out.Ranks.Rows, &out.Ranks.Liked, &out.Ranks.Within); err != nil {
			return fmt.Errorf("ranked comments: %w", err)
		}
		// pg_partition_tree has no row for a table without partitions.
		rows, err = tx.Query(ctx, `SELECT c.relname, sum(greatest(l.reltuples, 0))::bigint, sum(pg_total_relation_size(l.oid))::bigint
			FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			CROSS JOIN LATERAL (SELECT c.oid WHERE c.relkind = 'r' UNION ALL
				SELECT t.relid FROM pg_partition_tree(c.oid) t WHERE c.relkind = 'p' AND t.isleaf) p(oid)
			JOIN pg_class l ON l.oid = p.oid
			WHERE n.nspname = 'analysis' AND c.relkind IN ('r', 'p') AND NOT c.relispartition
			GROUP BY c.relname ORDER BY 3 DESC, 1 LIMIT 20`)
		if err != nil {
			return fmt.Errorf("table sizes: %w", err)
		}
		if out.Tables, err = pgx.CollectRows(rows, pgx.RowToStructByPos[TableSize]); err != nil {
			return fmt.Errorf("table sizes: %w", err)
		}
		return nil
	})
	return out, err
}
