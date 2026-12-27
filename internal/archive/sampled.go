package archive

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// inSample is core.InSample in ClickHouse: the top 53 bits of the first 8 bytes
// of SHA-256("sb-analysis sample:" + ID), as a fraction, are below the share.
const inSample = `bitShiftRight(reinterpretAsUInt64(reverse(substring(SHA256(concat('sb-analysis sample:', id)), 1, 8))), 11) / 9007199254740992 < ?`

// SampledComments gives up to n comments of a platform (by its code) with a
// text that a share of all comments takes in (core.InSample), from records of
// one month within the window: the first ones after an ID, in the order of the
// table, so that a call reads little more than it gives. It adds the rows it
// read to read. Fewer than n: the month has no more.
func (d *DB) SampledComments(ctx context.Context, m time.Time, w Window, platform, after string, share float64, n int, read *atomic.Uint64) ([]string, error) {
	rows, err := d.Conn.Query(d.Query(ctx, 0, read, clickhouse.Settings{"max_block_size": 8192, "optimize_read_in_order": 1, "read_in_order_use_buffering": 0}),
		`SELECT id FROM comments WHERE toYYYYMM(observed_at) = ? AND platform = ? AND id > ? AND observed_at >= ? AND observed_at < ?
			AND NOT partial AND text <> '' AND `+inSample+` ORDER BY platform, id LIMIT 1 BY id LIMIT ?`,
		month(m), platform, after, w.From, w.Until, share, n)
	if err != nil {
		return nil, fmt.Errorf("clickhouse: comments of the sample: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("clickhouse: comments of the sample: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("clickhouse: comments of the sample: %w", err)
	}
	return ids, nil
}
