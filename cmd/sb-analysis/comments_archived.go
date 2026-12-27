package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync/atomic"
	"text/tabwriter"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// archivedAges are how long ago the newest comments looked up were
// published: they show how soon ClickHouse has a comment.
var archivedAges = []time.Duration{0, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour, 2 * time.Hour, 6 * time.Hour}

// archivedBands are the report's rows: how long ago this database wrote the
// comment.
var archivedBands = []struct {
	name  string
	below time.Duration
}{{"under 10m", 10 * time.Minute}, {"10m to 1h", time.Hour}, {"1h to 6h", 6 * time.Hour}, {"over 6h", 1<<63 - 1}}

// commentsArchivedCmd runs "comments archived": some comments set aside are
// looked up by ID in the platform's ClickHouse, and their texts compared
// here. It changes nothing on either side.
func commentsArchivedCmd(args []string) error {
	fs := flag.NewFlagSet("comments archived", flag.ExitOnError)
	n := fs.Int("comments", 300, "look up about so many comments, and a third as many of the newest")
	rows := fs.Uint64("rows", 15_000_000, "read at most this many rows in ClickHouse (the login has 18 million an hour)")
	return withApp("comments", args, fs, func(ctx context.Context, a *app.App) error {
		if *n < 1 || *n > 5000 || *rows < 1 {
			return errors.New("--comments is 1 to 5000, and --rows at least 1")
		}
		c, err := archive.ConfigFromEnv(os.Getenv)
		if err != nil {
			return err
		}
		db, err := archive.Open(ctx, c, "sb-analysis-report")
		if err != nil {
			return err
		}
		defer func() { _ = db.Close() }()
		if err := db.CheckComments(ctx); err != nil {
			return err
		}
		held, err := a.Store.SomeHeld(ctx, *n, archivedAges, max(*n/3/len(archivedAges), 1))
		if err != nil {
			return err
		}
		return commentsArchived(ctx, held, db.CommentsByID, *rows, time.Now(), os.Stdout)
	})
}

// lookUp is archive.DB.CommentsByID.
type lookUp func(ctx context.Context, ids []string, w archive.Window, rows uint64, read *atomic.Uint64) (map[string]archive.StoredComment, error)

// archivedCount counts the comments of a platform and an age.
type archivedCount struct{ asked, same, other, missing int }

// commentsArchived looks the comments up, those observed on one day together,
// and prints what it found. It stops before reading more than rows.
func commentsArchived(ctx context.Context, held []store.HeldComment, look lookUp, rows uint64, now time.Time, w io.Writer) error {
	type group struct {
		platform string
		day      time.Time
	}
	groups := map[group][]store.HeldComment{}
	for _, h := range held {
		g := group{h.Item.Platform, h.Item.ObservedAt.UTC().Truncate(24 * time.Hour)}
		groups[g] = append(groups[g], h)
	}
	order := make([]group, 0, len(groups))
	for g := range groups {
		order = append(order, g)
	}
	sort.Slice(order, func(i, j int) bool { // the newest days first, should the rows run out
		if !order[i].day.Equal(order[j].day) {
			return order[i].day.After(order[j].day)
		}
		return order[i].platform < order[j].platform
	})
	counts := map[string][]archivedCount{}
	fields := map[string]int{}
	var read atomic.Uint64
	records, differ, left := 0, 0, 0
	start := time.Now()
	for _, g := range order {
		hs := groups[g]
		var found map[string]archive.StoredComment
		err := archive.ErrTooManyRows
		if used := read.Load(); used < rows && left == 0 {
			ids := make([]string, len(hs))
			for i, h := range hs {
				ids[i] = h.Item.ContentID
			}
			sort.Strings(ids)
			found, err = look(ctx, ids, archive.Window{From: g.day, Until: g.day.AddDate(0, 0, 1)}, rows-used, &read)
		}
		if errors.Is(err, archive.ErrTooManyRows) {
			left += len(hs)
			continue
		}
		if err != nil {
			return err
		}
		if counts[g.platform] == nil {
			counts[g.platform] = make([]archivedCount, len(archivedBands))
		}
		for _, h := range hs {
			band := 0
			for now.Sub(h.Since) >= archivedBands[band].below {
				band++
			}
			c := &counts[g.platform][band]
			c.asked++
			s, ok := found[h.Item.ContentID]
			switch {
			case !ok:
				c.missing++
			case !s.Has(h.Item.Text):
				c.other++
			default:
				c.same++
			}
			if ok && s.Item != nil && s.Item.Version == h.Item.Version {
				records++
				names, err := differing(h.Item, s.Item)
				if err != nil {
					return err
				}
				if len(names) > 0 {
					differ++
				}
				for _, n := range names {
					fields[n]++
				}
			}
		}
	}
	o := &ew{w: w}
	o.printf("comments set aside, looked up by ID in the platform's ClickHouse (%d rows read there, %s):\n", read.Load(), time.Since(start).Round(100*time.Millisecond))
	platforms := make([]string, 0, len(counts))
	for p := range counts {
		platforms = append(platforms, p)
	}
	sort.Strings(platforms)
	tw := tabwriter.NewWriter(o.w, 0, 4, 2, ' ', tabwriter.AlignRight)
	t := &ew{w: tw, err: o.err}
	t.printf("platform\twritten here\tlooked up\tsame text\tanother text\tnot there\t\n")
	var all archivedCount
	for _, p := range platforms {
		for i, c := range counts[p] {
			if c.asked == 0 {
				continue
			}
			t.printf("%s\t%s\t%d\t%d\t%d\t%d\t\n", p, archivedBands[i].name, c.asked, c.same, c.other, c.missing)
			all.asked, all.same, all.other, all.missing = all.asked+c.asked, all.same+c.same, all.other+c.other, all.missing+c.missing
		}
	}
	t.printf("all\t\t%d\t%d\t%d\t%d\t\n", all.asked, all.same, all.other, all.missing)
	if o.err = t.err; o.err == nil {
		o.err = tw.Flush()
	}
	if left > 0 {
		o.printf("%d more weren't looked up: more rows than allowed (--rows)\n", left)
	}
	o.printf("records of the same version: %d, of them %d with a difference", records, differ)
	names := make([]string, 0, len(fields))
	for f := range fields {
		names = append(names, f)
	}
	sort.Strings(names)
	for i, f := range names {
		names[i] = fmt.Sprintf("%s %d", f, fields[f])
	}
	if len(names) > 0 {
		o.printf(" (by field: %s)", strings.Join(names, ", "))
	}
	o.printf("\nnothing changed\n")
	return o.err
}

// differing names the fields in which the record kept here and the one made
// from ClickHouse's differ. Left out are those that never come with a
// record: what was read off the author's name here, and why it is read.
func differing(kept, stored *core.Item) ([]string, error) {
	fields := func(it core.Item) (map[string]json.RawMessage, error) {
		it.AuthorNameRead, it.AuthorLocation, it.ReadAs, it.ReadReason = false, nil, "", ""
		it.CreatedAt, it.ObservedAt = it.CreatedAt.UTC().Truncate(time.Microsecond), it.ObservedAt.UTC().Truncate(time.Microsecond)
		b, err := json.Marshal(it)
		if err != nil {
			return nil, err
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(b, &m); err != nil {
			return nil, err
		}
		for k, v := range m {
			if s := string(v); s == "null" || s == "[]" || s == `""` {
				delete(m, k)
			}
		}
		return m, nil
	}
	a, err := fields(*kept)
	if err != nil {
		return nil, err
	}
	b, err := fields(*stored)
	if err != nil {
		return nil, err
	}
	var out []string
	for k, v := range a {
		if string(b[k]) != string(v) {
			out = append(out, k)
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			out = append(out, k)
		}
	}
	return out, nil
}
