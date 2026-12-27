package archive

import (
	"context"
	"encoding/hex"
	"fmt"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/ext"
)

// VectorLimits are those of the login that finds the texts without a vector.
var VectorLimits = Limits{Memory: 2_000_000_000, GroupBySpill: 500_000_000, Seconds: 120}

// TextColumn is a text the platform's ClickHouse keeps, with its hash beside
// it, which ClickHouse makes itself.
type TextColumn struct{ Table, Text, Hash string }

// The texts that get a vector. A post's is its title, text and description
// together, as a reading has them.
var (
	PostTexts        = TextColumn{"posts", "full_text", "text_hash"}
	CommentTexts     = TextColumn{"comments", "text", "text_hash"}
	ImageTexts       = TextColumn{"media_analysis", "text_in_image", "text_in_image_hash"}
	DescriptionTexts = TextColumn{"media_analysis", "description", "description_hash"}
	TranscriptTexts  = TextColumn{"media_analysis", "transcript", "transcript_hash"}
)

// HashedText is a text and its hash, 16 bytes.
type HashedText struct{ Hash, Text string }

// vectorTable is the table of the vectors of a length.
func vectorTable(dims int) string { return "text_vectors_" + strconv.Itoa(dims) }

// CheckTexts makes sure the columns are there, and the table of the vectors.
func (d *DB) CheckTexts(ctx context.Context, c TextColumn, dims int) error {
	return d.Check(ctx, map[string][]string{c.Table: {"platform", "id", "observed_at", "written_at", c.Text, c.Hash},
		vectorTable(dims): {"text_hash", "piece", "pieces", "model"}})
}

// FirstText is when the oldest record of a table was observed (zero: it has
// none). It costs next to nothing.
func (d *DB) FirstText(ctx context.Context, c TextColumn) (time.Time, error) {
	var n uint64
	var at time.Time
	if err := d.Conn.QueryRow(d.Query(ctx, 0, nil, nil), "SELECT count(), min(observed_at) FROM "+c.Table).Scan(&n, &at); err != nil {
		return at, fmt.Errorf("clickhouse: %s: %w", c.Table, err)
	}
	if n == 0 {
		return time.Time{}, nil
	}
	return at.UTC(), nil
}

// TextsWritten gives up to n texts that were written to ClickHouse in the
// window, whenever they were observed, each once, in the order of their hashes
// from the one after a hash on. Fewer than n: the window has no more. It reads
// at most rows (else ErrTooManyRows) and adds what it read to read.
func (d *DB) TextsWritten(ctx context.Context, c TextColumn, w Window, after string, n int, rows uint64, read *atomic.Uint64) ([]HashedText, error) {
	q := "SELECT " + c.Hash + " AS h, any(" + c.Text + ") FROM " + c.Table + " WHERE written_at >= ? AND written_at < ? AND " + c.Text + " <> ''"
	args := []any{w.From, w.Until}
	if after != "" {
		q += " AND h > toFixedString(unhex(?), 16)"
		args = append(args, hex.EncodeToString([]byte(after)))
	}
	res, err := d.Conn.Query(d.Query(ctx, max(rows, 1), read, nil), q+" GROUP BY h ORDER BY h LIMIT ?", append(args, n)...)
	if err != nil {
		return nil, tooMany(c.Table, err)
	}
	defer func() { _ = res.Close() }()
	var out []HashedText
	for res.Next() {
		var t HashedText
		if err := res.Scan(&t.Hash, &t.Text); err != nil {
			return nil, fmt.Errorf("clickhouse: %s: %w", c.Table, err)
		}
		out = append(out, t)
	}
	if err := res.Err(); err != nil {
		return nil, tooMany(c.Table, err)
	}
	return out, nil
}

// TextsAfter gives about n texts of a platform (by its code) from the records
// of one month, in the order of the table: those of the items after an ID. A
// call reads little more than it gives. last is the ID to go on from; more is
// false once the month has no more.
func (d *DB) TextsAfter(ctx context.Context, c TextColumn, m time.Time, platform, after string, n int, rows uint64, read *atomic.Uint64) (out []HashedText, last string, more bool, err error) {
	res, err := d.Conn.Query(d.Query(ctx, max(rows, 1), read, clickhouse.Settings{"max_block_size": 8192, "optimize_read_in_order": 1, "read_in_order_use_buffering": 0}),
		"SELECT id, "+c.Hash+" AS h, "+c.Text+" AS t FROM "+c.Table+` WHERE toYYYYMM(observed_at) = ? AND platform = ? AND id > ?
			AND t <> '' ORDER BY platform, id LIMIT 1 BY id, h LIMIT ?`, month(m), platform, after, n)
	if err != nil {
		return nil, "", false, tooMany(c.Table, err)
	}
	defer func() { _ = res.Close() }()
	var ids []string
	for res.Next() {
		var id string
		var t HashedText
		if err := res.Scan(&id, &t.Hash, &t.Text); err != nil {
			return nil, "", false, fmt.Errorf("clickhouse: %s: %w", c.Table, err)
		}
		ids, out = append(ids, id), append(out, t)
	}
	if err := res.Err(); err != nil {
		return nil, "", false, tooMany(c.Table, err)
	}
	if len(ids) < n {
		return out, "", false, nil
	}
	// The last item may have more texts than fitted in: the next call begins
	// with it, unless all of these are its.
	last = ids[n-1]
	for i := n - 1; i > 0; i-- {
		if ids[i-1] != last {
			return out[:i], ids[i-1], true, nil
		}
	}
	return out, last, true, nil
}

// WithVector gives those of the hashes whose text has its vectors of a model
// and length, every piece of it.
func (d *DB) WithVector(ctx context.Context, dims int, model string, hashes []string, rows uint64, read *atomic.Uint64) (map[string]bool, error) {
	tab, err := ext.NewTable("wanted_texts", ext.Column("text_hash", "FixedString(16)"))
	if err != nil {
		return nil, err
	}
	for _, h := range hashes {
		if err := tab.Append(h); err != nil {
			return nil, err
		}
	}
	res, err := d.Conn.Query(d.Query(ctx, max(rows, 1), read, nil, tab), "SELECT text_hash FROM "+vectorTable(dims)+` WHERE model = ?
		AND text_hash IN (SELECT text_hash FROM wanted_texts) GROUP BY text_hash HAVING uniqExact(piece) >= max(pieces)`, model)
	if err != nil {
		return nil, tooMany(vectorTable(dims), err)
	}
	defer func() { _ = res.Close() }()
	out := make(map[string]bool)
	for res.Next() {
		var h string
		if err := res.Scan(&h); err != nil {
			return nil, fmt.Errorf("clickhouse: %s: %w", vectorTable(dims), err)
		}
		out[h] = true
	}
	if err := res.Err(); err != nil {
		return nil, tooMany(vectorTable(dims), err)
	}
	return out, nil
}
