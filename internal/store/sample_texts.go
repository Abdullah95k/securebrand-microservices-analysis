package store

import (
	"context"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// SampleTexts draws n texts at random that were published since a time and
// that the AI read on route: the same ones for the same seed, as long as no
// more are read. A post brings at most perThread of its comments, so one that
// draws thousands isn't the whole sample. Read-only.
func (s *Store) SampleTexts(ctx context.Context, route string, since time.Time, n, perThread int, seed uint64) ([]core.Item, error) {
	rows, err := s.DB.Query(ctx, `
		SELECT created_at, content_id FROM (
			SELECT a.created_at, a.content_id, coalesce(c.thread_id, a.content_id) AS thread,
				row_number() OVER (PARTITION BY coalesce(c.thread_id, a.content_id) ORDER BY md5(a.content_id || $4), a.content_id) AS nth
			FROM analysis.analyses a
			JOIN analysis.content_items c ON c.created_at = a.created_at AND c.content_id = a.content_id
			WHERE a.is_current AND NOT a.refused AND a.route = $1 AND a.created_at >= $2 AND c.status = 'visible' AND c.text <> ''
		) t WHERE nth <= $5
		ORDER BY md5(thread || $4), thread, nth
		LIMIT $3`, route, since, n, strconv.FormatUint(seed, 10), perThread)
	if err != nil {
		return nil, err
	}
	var ats []time.Time
	var ids []string
	var at time.Time
	var id string
	if _, err := pgx.ForEachRow(rows, []any{&at, &id}, func() error {
		ats, ids = append(ats, at), append(ids, id)
		return nil
	}); err != nil {
		return nil, err
	}
	found, err := s.LoadItems(ctx, ats, ids)
	if err != nil {
		return nil, err
	}
	out := make([]core.Item, 0, len(ids))
	for _, id := range ids {
		if it, ok := found[id]; ok {
			out = append(out, it)
		}
	}
	return out, nil
}
