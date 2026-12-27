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
func (c StoredComment) Has(text string) bool {
	for _, t := range c.texts {
		if strings.TrimSpace(t) == strings.TrimSpace(text) {
			return true
		}
	}
	return false
}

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
	tab, err := ext.NewTable("wanted_ids", ext.Column("id", "String"))
	if err != nil {
		return nil, err
	}
	var codes []string // the table has the platforms by the IDs' own code
	for _, id := range ids {
		if err := tab.Append(id); err != nil {
			return nil, err
		}
		if c := core.PlatformCode(id); !slices.Contains(codes, c) {
			codes = append(codes, c)
		}
	}
	res, err := d.Conn.Query(Query(ctx, max(rows, 1), read, nil, tab), `SELECT id, argMax(event, (version, event_id)), argMax(event_proto, (version, event_id)), groupUniqArray(text)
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
