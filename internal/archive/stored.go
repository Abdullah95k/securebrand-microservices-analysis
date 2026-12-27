package archive

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/ClickHouse/clickhouse-go/v2/ext"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/adapter"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// StoredComment is what the platform's ClickHouse has of one comment.
type StoredComment struct {
	// Item is its newest record with a text, mapped as the same record from
	// Kafka is.
	Item *core.Item
	// texts are those of all its records looked at.
	texts []string
}

// NewStoredComment is a comment whose records carry the texts.
func NewStoredComment(it *core.Item, texts ...string) StoredComment {
	return StoredComment{Item: it, texts: texts}
}

// Has says whether one of its records carries the text, so that a copy of it
// elsewhere isn't the last one.
func (c StoredComment) Has(text string) bool { return hasText(c.texts, text) }

func hasText(texts []string, text string) bool {
	return slices.ContainsFunc(texts, func(t string) bool { return strings.TrimSpace(t) == strings.TrimSpace(text) })
}

// StoredTexts are the texts the platform's ClickHouse has of one comment, and
// the version of its newest record.
type StoredTexts struct {
	Version int64
	texts   []string
}

// NewStoredTexts is a comment whose newest record has the version and whose
// records carry the texts.
func NewStoredTexts(version int64, texts ...string) StoredTexts {
	return StoredTexts{Version: version, texts: texts}
}

// Has says whether one of its records carries the text.
func (c StoredTexts) Has(text string) bool { return hasText(c.texts, text) }

// commentColumns are those CommentsByID reads.
var commentColumns = map[string][]string{"comments": {"platform", "id", "observed_at", "version", "event_id", "partial", "text", "event", "event_proto"}}

// CommentsByID gives the comments among ids that the platform's ClickHouse
// has, by ID, from records observed in the window. A record that says only
// that something changed (a partial one) isn't looked at. The table is sorted
// by ID, so many IDs near each other in one call cost far less than the same
// ones in several calls; the window leaves out whole parts of the table. It
// reads at most rows (else ErrTooManyRows, and nothing is given) and adds
// what it read to read.
func (d *DB) CommentsByID(ctx context.Context, ids []string, w Window, rows uint64, read *atomic.Uint64) (map[string]StoredComment, error) {
	tab, codes, err := wantedIDs(ids)
	if err != nil {
		return nil, err
	}
	res, err := d.Conn.Query(d.Query(ctx, max(rows, 1), read, nil, tab), `SELECT id, argMax(event, (version, event_id)), argMax(event_proto, (version, event_id)), groupUniqArray(text)
		FROM comments WHERE platform IN (?) AND id IN (SELECT id FROM wanted_ids) AND observed_at >= ? AND observed_at < ? AND NOT partial
		GROUP BY id`, codes, w.From, w.Until)
	if err != nil {
		return nil, tooMany("comments", err)
	}
	defer func() { _ = res.Close() }()
	out := make(map[string]StoredComment, len(ids))
	for res.Next() {
		var id, js, pb string
		var c StoredComment
		if err := res.Scan(&id, &js, &pb, &c.texts); err != nil {
			return nil, fmt.Errorf("clickhouse: comments: %w", err)
		}
		if c.Item, err = storedItem(js, pb); err != nil {
			return nil, err
		}
		out[id] = c
	}
	if err := res.Err(); err != nil {
		return nil, tooMany("comments", err)
	}
	return out, nil
}

// CommentTexts is CommentsByID without the records themselves: it reads and
// carries far less, for many comments of which only the texts are compared.
func (d *DB) CommentTexts(ctx context.Context, ids []string, w Window, rows uint64, read *atomic.Uint64) (map[string]StoredTexts, error) {
	tab, codes, err := wantedIDs(ids)
	if err != nil {
		return nil, err
	}
	res, err := d.Conn.Query(d.Query(ctx, max(rows, 1), read, nil, tab), `SELECT id, toInt64(max(version)), groupUniqArray(text)
		FROM comments WHERE platform IN (?) AND id IN (SELECT id FROM wanted_ids) AND observed_at >= ? AND observed_at < ? AND NOT partial
		GROUP BY id`, codes, w.From, w.Until)
	if err != nil {
		return nil, tooMany("comments", err)
	}
	defer func() { _ = res.Close() }()
	out := make(map[string]StoredTexts, len(ids))
	for res.Next() {
		var id string
		var c StoredTexts
		if err := res.Scan(&id, &c.Version, &c.texts); err != nil {
			return nil, fmt.Errorf("clickhouse: comments: %w", err)
		}
		out[id] = c
	}
	if err := res.Err(); err != nil {
		return nil, tooMany("comments", err)
	}
	return out, nil
}

// StoredReadings are the readings the platform's ClickHouse has of one post or
// comment, audits aside.
type StoredReadings struct{ keys []string }

// NewStoredReading is an item with one reading.
func NewStoredReading(version int64, inputHash []byte) StoredReadings {
	return StoredReadings{keys: []string{readingKey(version, inputHash)}}
}

func readingKey(version int64, inputHash []byte) string {
	return fmt.Sprintf("%d:%x", version, inputHash)
}

// Has says whether the reading of this input that was published as this version
// is there.
func (r StoredReadings) Has(version int64, inputHash []byte) bool {
	return slices.Contains(r.keys, readingKey(version, inputHash))
}

// HasInput says whether any reading of this input is there.
func (r StoredReadings) HasInput(inputHash []byte) bool {
	return slices.ContainsFunc(r.keys, func(k string) bool { return strings.HasSuffix(k, fmt.Sprintf(":%x", inputHash)) })
}

// ReadingsByID gives the readings of the items among ids, by ID, that were made
// in the window. Its limits are those of CommentsByID.
func (d *DB) ReadingsByID(ctx context.Context, ids []string, w Window, rows uint64, read *atomic.Uint64) (map[string]StoredReadings, error) {
	tab, codes, err := wantedIDs(ids)
	if err != nil {
		return nil, err
	}
	res, err := d.Conn.Query(d.Query(ctx, max(rows, 1), read, nil, tab), `SELECT id, groupUniqArray(concat(toString(version), ':', lower(input_hash)))
		FROM item_analysis WHERE platform IN (?) AND id IN (SELECT id FROM wanted_ids) AND observed_at >= ? AND observed_at < ? AND purpose <> 'audit'
		GROUP BY id`, codes, w.From, w.Until)
	if err != nil {
		return nil, tooMany("readings", err)
	}
	defer func() { _ = res.Close() }()
	out := make(map[string]StoredReadings, len(ids))
	for res.Next() {
		var id string
		var r StoredReadings
		if err := res.Scan(&id, &r.keys); err != nil {
			return nil, fmt.Errorf("clickhouse: readings: %w", err)
		}
		out[id] = r
	}
	if err := res.Err(); err != nil {
		return nil, tooMany("readings", err)
	}
	return out, nil
}

// wantedIDs is the table of the IDs a query asks for, and their platforms by
// the IDs' own code, as ClickHouse has them.
func wantedIDs(ids []string) (tab *ext.Table, codes []string, err error) {
	if tab, err = ext.NewTable("wanted_ids", ext.Column("id", "String")); err != nil {
		return nil, nil, err
	}
	for _, id := range ids {
		if err := tab.Append(id); err != nil {
			return nil, nil, err
		}
		if c := core.PlatformCode(id); !slices.Contains(codes, c) {
			codes = append(codes, c)
		}
	}
	return tab, codes, nil
}

// CheckComments makes sure the table has the columns CommentsByID reads.
func (d *DB) CheckComments(ctx context.Context) error { return d.Check(ctx, commentColumns) }

// storedItem maps a comment's record as the platform's writer keeps it: as
// JSON, and as the bytes it came in when they hold a field the writer didn't
// know yet.
func storedItem(js, pb string) (*core.Item, error) {
	var m contentv1.Comment
	var err error
	if pb != "" {
		err = proto.Unmarshal([]byte(pb), &m)
	} else {
		err = protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal([]byte(js), &m)
	}
	if err != nil { // the error can quote the record: not passed on
		return nil, errors.New("clickhouse: comments: a stored record can't be read")
	}
	return adapter.FromContractComment(&m), nil
}
