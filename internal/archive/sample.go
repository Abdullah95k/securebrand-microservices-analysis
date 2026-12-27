package archive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/ext"
)

// Window is the time the rows were observed in: From included, Until not.
type Window struct{ From, Until time.Time }

// ErrTooManyRows: a read would pass the most rows allowed. Nothing of that
// read was read.
var ErrTooManyRows = errors.New("too many rows to read")

// budget is the rows a report may still read.
type budget struct {
	left uint64
	used atomic.Uint64
}

func (b *budget) rest() uint64 {
	if u := b.used.Load(); u < b.left {
		return b.left - u
	}
	return 0
}

// check gives an error when a read of n rows doesn't fit.
func (b *budget) check(what string, n uint64) error {
	if rest := b.rest(); n > rest {
		return fmt.Errorf("%w: %s: %d, and --rows allows %d", ErrTooManyRows, what, n, rest)
	}
	return nil
}

// The tables are kept sorted by platform and ID. A sample takes whole
// blocks of rows, evenly spread by their place in each part of the table:
// only those are read, so a month of 28 million comments fits the login's
// hourly limit.
const (
	commentBlock = 8192
	// readingBlock is small, for many places in the table: the texts of
	// readings next to each other are next to each other too.
	readingBlock = 1024
)

// blocks lists every step-th block of size rows up to rows. No part is
// longer than the table.
func blocks(rows, size, step uint64) []uint64 {
	out := []uint64{0}
	for b := step; b*size < rows; b += step {
		out = append(out, b)
	}
	return out
}

// CommentSample is what Comments read.
type CommentSample struct {
	// Comments read, each once, by its newest text. Of: about how many the
	// window holds.
	Comments, Of int64
	// Days with a comment, by Iraq's calendar.
	Days int
	Rows uint64 // read in ClickHouse
}

// commentsColumns are those Comments reads.
var commentsColumns = map[string][]string{"comments": {"platform", "id", "version", "observed_at", "text"}}

const sampleOf = 1_000_000

// Comments gives fn the text of an even sample of the comments observed in
// the window, about one in oneIn. It reads at most maxRows rows of the
// table, as many blocks as that allows, so the comments of one post don't
// weigh more than they should.
func (d *DB) Comments(ctx context.Context, w Window, oneIn, maxRows uint64, fn func(text string)) (CommentSample, error) {
	var out CommentSample
	if oneIn < 1 {
		return out, errors.New("a sample is one in 1 or more")
	}
	if err := d.Check(ctx, commentsColumns); err != nil {
		return out, err
	}
	// Whole months, as the table is split by them: a part of one is taken
	// by the row, so that the sample's share of the whole stays known.
	const where = ` FROM comments WHERE toYYYYMM(observed_at) >= ? AND toYYYYMM(observed_at) <= ?`
	const some = where + ` AND intDiv(_part_offset, ?) IN (?)`
	from, last := month(w.From), month(w.Until.Add(-time.Microsecond))
	all, err := d.Estimate(ctx, "SELECT id"+where, from, last)
	if err != nil || all == 0 {
		return out, err
	}
	// As many blocks as maxRows allows. Whole stretches of the index are
	// read, so the first try can be too many.
	var in []uint64
	step := all/max(maxRows, 1) + 1
	for ; ; step += step/8 + 1 {
		if step > oneIn {
			return out, fmt.Errorf("%w: one in %d of %d comments; allow more (--rows) or take fewer (--sample)", ErrTooManyRows, oneIn, all)
		}
		in = blocks(all, commentBlock, step)
		n, err := d.Estimate(ctx, "SELECT id"+some, from, last, uint64(commentBlock), in)
		if err != nil {
			return out, err
		}
		if n <= maxRows {
			break
		}
	}
	// Of the blocks' comments, the share that makes it one in oneIn. The
	// rows left out are one group, counted only.
	share := float64(step) / float64(oneIn)
	b := &budget{left: maxRows}
	rows, err := d.Conn.Query(d.Query(ctx, maxRows, &b.used, nil), `SELECT toBool(kept), argMax(if(kept, text, ''), version),
			toDate(min(observed_at), 'Asia/Baghdad'), count(),
			observed_at >= ? AND observed_at < ? AND cityHash64(platform, id) % ? < ? AND text != '' AS kept`+some+`
		GROUP BY kept, if(kept, toString(platform), ''), if(kept, id, '')`,
		w.From.UTC(), w.Until.UTC(), uint64(sampleOf), uint64(share*sampleOf), from, last, uint64(commentBlock), in)
	if err != nil {
		return out, fmt.Errorf("clickhouse: comments: %w", err)
	}
	defer func() { _ = rows.Close() }()
	days := map[time.Time]bool{}
	var taken uint64
	for rows.Next() {
		var kept bool
		var text string
		var day time.Time
		var n uint64
		var k uint8
		if err := rows.Scan(&kept, &text, &day, &n, &k); err != nil {
			return out, fmt.Errorf("clickhouse: comments: %w", err)
		}
		taken += n
		if !kept {
			continue
		}
		out.Comments++
		days[day] = true
		fn(text)
	}
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("clickhouse: comments: %w", err)
	}
	out.Days, out.Rows = len(days), b.used.Load()
	if taken > 0 {
		out.Of = int64(float64(out.Comments) / share * float64(all) / float64(taken))
	}
	return out, nil
}

// month is t's month as the tables are split: 202611.
func month(t time.Time) uint32 {
	t = t.UTC()
	return uint32(t.Year()*100 + int(t.Month())) // #nosec G115 -- a year and a month
}

// Name is one entry of a reading that has no entity ID, with the texts its
// name may stand in.
type Name struct {
	Type, Name string
	Text       string // the item's own
	Page       string // the page's name
	Post       string // the text of the post a comment is under
}

// NameSample is what Names read.
type NameSample struct {
	Readings int64 // read, each item once by its newest reading
	NoText   int64 // entries left out: the archive holds no text of the item
	Rows     uint64
}

// namesColumns are those Names reads.
var namesColumns = map[string][]string{
	"item_analysis": {"platform", "id", "version", "event_id", "observed_at", "content_kind", "account_name", "post_id",
		"entity_ids", "entity_types", "entities", "purpose", "refused"},
	"comments": {"platform", "id", "version", "text"},
	"posts":    {"platform", "id", "version", "title", "text", "description", "account_display_name"},
}

// maxNames is the most entries held in memory with their texts.
const maxNames = 500_000

type item struct{ platform, id string }

// Names gives fn the entries without an entity ID, of the types given and
// from the text itself, of an even sample of the readings observed in the
// window, about one in oneIn. It reads at most maxRows rows in all.
func (d *DB) Names(ctx context.Context, w Window, types []string, oneIn, maxRows uint64, fn func(Name)) (NameSample, error) {
	var out NameSample
	if oneIn < 1 {
		return out, errors.New("a sample is one in 1 or more")
	}
	if err := d.Check(ctx, namesColumns); err != nil {
		return out, err
	}
	const where = ` FROM item_analysis WHERE observed_at >= ? AND observed_at < ?`
	const some = where + ` AND intDiv(_part_offset, ?) IN (?)`
	all, err := d.Estimate(ctx, "SELECT id"+where, w.From.UTC(), w.Until.UTC())
	if err != nil || all == 0 {
		return out, err
	}
	b := &budget{left: maxRows}
	in := blocks(all, readingBlock, oneIn)
	args := []any{w.From.UTC(), w.Until.UTC(), uint64(readingBlock), in}
	n, err := d.Estimate(ctx, "SELECT id"+some, args...)
	if err != nil {
		return out, err
	}
	if err := b.check("the readings", n); err != nil {
		return out, err
	}
	rows, err := d.Conn.Query(d.Query(ctx, b.rest(), &b.used, nil), `SELECT platform, id, c.1, c.2, c.3,
			toBool(NOT c.5 AND arrayExists((i, t) -> i = '' AND t IN (?), c.6, c.7)) AS open, if(open, c.4, '')
		FROM (SELECT platform, id, argMaxIf(tuple(content_kind, account_name, post_id, entities, refused, entity_ids, entity_types),
				(version, event_id), purpose != 'audit') AS c, countIf(purpose != 'audit') AS n`+some+` GROUP BY platform, id)
		WHERE n > 0`, append([]any{types}, args...)...)
	if err != nil {
		return out, fmt.Errorf("clickhouse: readings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	type entry struct {
		of, post     item
		kind, page   string
		typ, written string
	}
	var entries []entry
	for rows.Next() {
		var e entry
		var open bool
		var list string
		if err := rows.Scan(&e.of.platform, &e.of.id, &e.kind, &e.page, &e.post.id, &open, &list); err != nil {
			return out, fmt.Errorf("clickhouse: readings: %w", err)
		}
		out.Readings++
		if !open {
			continue
		}
		e.post.platform = e.of.platform
		var ents []struct {
			ID     string `json:"entity_id"`
			Name   string `json:"name"`
			Type   string `json:"type"`
			Origin string `json:"origin"`
		}
		if err := json.Unmarshal([]byte(list), &ents); err != nil {
			// The error can hold a piece of the text.
			return out, errors.New("clickhouse: readings: an item's entities are no list of the contract's")
		}
		for _, x := range ents {
			if x.ID == "" && x.Origin == "text" && slices.Contains(types, x.Type) {
				e.typ, e.written = x.Type, x.Name
				entries = append(entries, e)
			}
		}
		if len(entries) > maxNames {
			return out, fmt.Errorf("more than %d entries: take fewer readings (--sample)", maxNames)
		}
	}
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("clickhouse: readings: %w", err)
	}

	comments, posts := map[item]string{}, map[item]string{}
	pages := map[item]string{}
	for _, e := range entries {
		if e.kind == "post" {
			posts[e.of] = ""
			continue
		}
		comments[e.of] = ""
		if e.post.id != "" {
			posts[e.post] = ""
		}
	}
	if err := d.texts(ctx, b, "comments", "text", "''", comments, nil); err != nil {
		return out, err
	}
	if err := d.texts(ctx, b, "posts", "arrayStringConcat(arrayFilter(x -> x != '', [title, text, description]), '\\n\\n')",
		"account_display_name", posts, pages); err != nil {
		return out, err
	}
	for _, e := range entries {
		n := Name{Type: e.typ, Name: e.written, Page: e.page}
		of := e.post
		if e.kind == "post" {
			of, n.Text = e.of, posts[e.of]
		} else {
			n.Text, n.Post = comments[e.of], posts[e.post]
		}
		if n.Page == "" {
			n.Page = pages[of]
		}
		if n.Text == "" {
			out.NoText++
			continue
		}
		fn(n)
	}
	out.Rows = b.used.Load()
	return out, nil
}

// texts fills in the newest text of each item, and its page's name when
// pages is given. The IDs go with the query as an external table, so only
// the blocks that can hold one are read.
func (d *DB) texts(ctx context.Context, b *budget, table, text, page string, of, pages map[item]string) error {
	byPlatform := map[string][]string{}
	for i := range of {
		byPlatform[i.platform] = append(byPlatform[i.platform], i.id)
	}
	for platform, ids := range byPlatform {
		tab, err := ext.NewTable("wanted_ids", ext.Column("id", "String"))
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := tab.Append(id); err != nil {
				return err
			}
		}
		rows, err := d.Conn.Query(d.Query(ctx, max(b.rest(), 1), &b.used, nil, tab), `SELECT id, argMaxIf(t, version, t != ''), argMaxIf(p, version, p != '')
			FROM (SELECT id, version, `+text+` AS t, `+page+` AS p FROM `+table+`
				WHERE platform = ? AND id IN (SELECT id FROM wanted_ids)) GROUP BY id`, platform)
		if err != nil {
			return tooMany(table, err)
		}
		for rows.Next() {
			var id, t, p string
			if err := rows.Scan(&id, &t, &p); err != nil {
				_ = rows.Close()
				return fmt.Errorf("clickhouse: %s: %w", table, err)
			}
			of[item{platform, id}] = t
			if pages != nil {
				pages[item{platform, id}] = p
			}
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return tooMany(table, err)
		}
	}
	return nil
}

// tooMany tells ClickHouse's own stop at max_rows_to_read apart.
func tooMany(table string, err error) error {
	if strings.Contains(err.Error(), "TOO_MANY_ROWS") || strings.Contains(err.Error(), "Limit for rows") {
		return fmt.Errorf("%w: the texts in %s: take fewer readings (--sample) or allow more (--rows)", ErrTooManyRows, table)
	}
	return fmt.Errorf("clickhouse: %s: %w", table, err)
}
