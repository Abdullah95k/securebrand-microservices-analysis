package archive

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/ext"
)

// setColumns are those the queries here read beside CommentsByID's.
var setColumns = map[string][]string{"comments": {"platform", "id", "observed_at", "account_id", "post_id", "published_at", "partial", "text"}}

// setComments are the comments with a text under the accounts and the posts in
// set_keys, published since then, from records of one month within the window.
// Their IDs go along as a table of the query's own, so that no query log has
// them.
const setComments = `FROM comments WHERE toYYYYMM(observed_at) = ? AND platform = ? AND id > ? AND observed_at >= ? AND observed_at < ?
	AND (account_id IN (SELECT key FROM set_keys) OR post_id IN (SELECT key FROM set_keys))
	AND coalesce(published_at, observed_at) >= ? AND NOT partial AND text <> ''`

func setKeys(keys []string) (*ext.Table, error) {
	tab, err := ext.NewTable("set_keys", ext.Column("key", "String"))
	if err != nil {
		return nil, err
	}
	for _, k := range keys {
		if err := tab.Append(k); err != nil {
			return nil, err
		}
	}
	return tab, nil
}

// SetComments gives up to n comments of a platform (by its code) under any of
// the accounts and posts in keys, published from w.From on, out of the records
// of one month within the window: the first ones after an ID, in the order of the
// table. No index leads to an account's comments, so a call reads the platform's
// month from that ID on until it has n: it reads at most rows (else
// ErrTooManyRows, and nothing is given) and adds what it read to read. Fewer
// than n: the month has no more.
func (d *DB) SetComments(ctx context.Context, m time.Time, w Window, platform, after string, keys []string, n int, rows uint64, read *atomic.Uint64) ([]string, error) {
	tab, err := setKeys(keys)
	if err != nil {
		return nil, err
	}
	res, err := d.Conn.Query(d.Query(ctx, max(rows, 1), read, clickhouse.Settings{"max_block_size": 8192, "optimize_read_in_order": 1, "read_in_order_use_buffering": 0}, tab),
		`SELECT id `+setComments+` ORDER BY platform, id LIMIT 1 BY id LIMIT ?`,
		month(m), platform, after, w.From, w.Until, w.From, n)
	if err != nil {
		return nil, tooMany("comments of the set", err)
	}
	defer func() { _ = res.Close() }()
	var ids []string
	for res.Next() {
		var id string
		if err := res.Scan(&id); err != nil {
			return nil, fmt.Errorf("clickhouse: comments of the set: %w", err)
		}
		ids = append(ids, id)
	}
	if err := res.Err(); err != nil {
		return nil, tooMany("comments of the set", err)
	}
	return ids, nil
}

// SetCount is how many comments SetComments gives of a platform in all months of
// the window, and under how many posts.
type SetCount struct{ Comments, Posts int64 }

// CountSet counts them, for one platform.
func (d *DB) CountSet(ctx context.Context, w Window, platform string, keys []string, read *atomic.Uint64) (SetCount, error) {
	var c SetCount
	tab, err := setKeys(keys)
	if err != nil {
		return c, err
	}
	var comments, posts uint64
	if err := d.Conn.QueryRow(d.Query(ctx, 0, read, nil, tab), `SELECT uniqExact(id), uniqExact(post_id) FROM comments
		WHERE platform = ? AND observed_at >= ? AND observed_at < ?
			AND (account_id IN (SELECT key FROM set_keys) OR post_id IN (SELECT key FROM set_keys))
			AND coalesce(published_at, observed_at) >= ? AND NOT partial AND text <> ''`,
		platform, w.From, w.Until, w.From).Scan(&comments, &posts); err != nil {
		return c, fmt.Errorf("clickhouse: comments of the set: %w", err)
	}
	return SetCount{int64(comments), int64(posts)}, nil
}

// CheckSet makes sure the table has the columns SetComments reads.
func (d *DB) CheckSet(ctx context.Context) error { return d.Check(ctx, setColumns) }
