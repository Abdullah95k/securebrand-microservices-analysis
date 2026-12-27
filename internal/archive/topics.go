package archive

import (
	"context"
	"fmt"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
)

// topicsColumns are those Topics reads.
var topicsColumns = map[string][]string{"topic_updates": {"id", "event_id", "observed_at", "version", "parent_id", "name_en", "name_ar",
	"topic_status", "merged_into"}}

// topicsMost is the most rows Topics may read: the table has one for each
// change of the topic list.
const topicsMost = 1_000_000

// Topics gives the topics decided in the window (approved, merged or
// rejected), each as the newest decision in it left it. The topics of the
// taxonomy file, and those only proposed, were never published.
func (d *DB) Topics(ctx context.Context, w Window) ([]taxonomy.Decided, error) {
	if err := d.Check(ctx, topicsColumns); err != nil {
		return nil, err
	}
	rows, err := d.Conn.Query(d.Query(ctx, topicsMost, nil, nil), `SELECT id, x.1, x.2, x.3, x.4, x.5 FROM (
			SELECT id, argMax((parent_id, name_en, name_ar, toString(topic_status), merged_into), (version, event_id)) AS x
			FROM topic_updates WHERE observed_at >= ? AND observed_at < ? AND id != '' GROUP BY id)
		WHERE x.4 IN (?, ?, ?) ORDER BY id`, w.From.UTC(), w.Until.UTC(), taxonomy.Active, taxonomy.Merged, taxonomy.Rejected)
	if err != nil {
		return nil, fmt.Errorf("clickhouse: topics: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []taxonomy.Decided
	for rows.Next() {
		var t taxonomy.Decided
		if err := rows.Scan(&t.ID, &t.Parent, &t.EN, &t.AR, &t.Status, &t.Into); err != nil {
			return nil, fmt.Errorf("clickhouse: topics: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("clickhouse: topics: %w", err)
	}
	return out, nil
}
