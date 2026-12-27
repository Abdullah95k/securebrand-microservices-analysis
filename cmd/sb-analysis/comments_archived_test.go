package main

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
)

// TestCommentsArchived: comments set aside, kept whole or short, are looked
// up by the day they were observed; the report tells the same text, another
// one, a missing comment and a record that differs apart, by age, stops at
// the rows allowed and names no comment.
func TestCommentsArchived(t *testing.T) {
	db := testenv.Postgres(t)
	ctx := context.Background()
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	st := store.New(db, time.UTC)
	st.CommentTop, st.CommentShare = 50, 0.1
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := st.EnsureMonths(ctx, now, now.AddDate(0, -1, 0)); err != nil {
		t.Fatal(err)
	}
	items := map[string]*core.Item{}
	hold := func(id string, at time.Time) {
		t.Helper()
		it := &core.Item{ContentID: id, Platform: "tiktok", Kind: core.KindReply, SourceID: "tt:account:1", ThreadID: "tt:post:1", ParentID: "tt:comment:9",
			AuthorKey: []byte("tt:account:2"), AuthorID: "tt:account:2", CreatedAt: at, ObservedAt: at, Version: 7, Depth: 1, Text: "نص " + id,
			Status: core.StatusVisible, Accounts: []core.Account{{ID: "tt:account:2", Platform: "tiktok", Handle: "ali", URL: "https://www.tiktok.com/@ali"}}}
		if _, err := st.Ingest(ctx, []*core.Item{it}, func(*core.Item) store.Plan {
			return store.Plan{Route: core.RouteComment, Lane: core.LaneBatch, Priority: core.PriorityNormal}
		}); err != nil {
			t.Fatal(err)
		}
		c := *it
		items[id] = &c
	}
	var ids []string // outside the sample, so set aside
	for i := 0; len(ids) < 6; i++ {
		if id := fmt.Sprintf("tt:comment:%d", i); !core.InSample(id, st.CommentShare) {
			ids = append(ids, id)
		}
	}
	yesterday := now.Truncate(24 * time.Hour).Add(-12 * time.Hour)
	for i, id := range ids {
		st.ShortHolds = i%2 == 1
		at := now.Truncate(24 * time.Hour)
		if i == 5 {
			at = yesterday
		}
		hold(id, at)
	}
	if _, err := db.Exec(ctx, `UPDATE analysis.comment_holds SET updated_at = now() - interval '7 hours' WHERE content_id = $1`, ids[2]); err != nil {
		t.Fatal(err)
	}
	held, err := st.SomeHeld(ctx, 100, archivedAges, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(held) != 6 {
		t.Fatalf("%d comments taken, want all 6 once", len(held))
	}
	asked := 0
	look := func(_ context.Context, want []string, w archive.Window, rows uint64, read *atomic.Uint64) (map[string]archive.StoredComment, error) {
		asked++
		if rows < 10 {
			return nil, fmt.Errorf("%w: comments", archive.ErrTooManyRows)
		}
		read.Add(10)
		out := map[string]archive.StoredComment{}
		for _, id := range want {
			it := *items[id]
			if it.ObservedAt.Before(w.From) || !it.ObservedAt.Before(w.Until) {
				t.Errorf("%s asked for on another day", id)
			}
			text := it.Text
			switch id {
			case ids[0]:
				continue
			case ids[1]:
				text = "آخر"
			case ids[2]:
				it.LangHint = "ar"
			}
			out[id] = archive.NewStoredComment(&it, text)
		}
		return out, nil
	}
	report := func(rows uint64) string {
		t.Helper()
		var b bytes.Buffer
		if err := commentsArchived(ctx, held, look, rows, time.Now(), &b); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(b.String(), "tt:") || strings.Contains(b.String(), "نص") {
			t.Errorf("a comment in:\n%s", b.String())
		}
		return strings.Join(strings.Fields(b.String()), " ")
	}
	for rows, wants := range map[uint64][]string{
		100: {"(20 rows read there", "tiktok under 10m 5 3 1 1 tiktok over 6h 1 1 0 0 all 6 4 1 1", "same version: 5, of them 1 with a difference (by field: LangHint 1) nothing changed"},
		15:  {"(10 rows read there", "all 5 3 1 1", "1 more weren't looked up"}, // the newest day only
	} {
		got := report(rows)
		for _, want := range wants {
			if !strings.Contains(got, want) {
				t.Errorf("%d rows: no %q in:\n%s", rows, want, got)
			}
		}
	}
	if asked != 4 {
		t.Errorf("asked %d times, want 4 (a day at a time)", asked)
	}
}
