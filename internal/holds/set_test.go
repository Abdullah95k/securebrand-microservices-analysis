package holds

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

const (
	setSearch = `SELECT concat_ws('/', looked, known, missing, read, (done_at IS NOT NULL)::text) FROM analysis.full_read_searches ORDER BY id`
	setKeys   = `SELECT key || ' ' || coalesce(search_id::text, '-') || ' ' || (searched_at IS NOT NULL)::text FROM analysis.full_read_from ORDER BY key`
	setQueued = `SELECT q.content_id || ' ' || c.read_reason || ' ' || q.priority || '/' || q.old_order FROM analysis.analysis_queue q
		JOIN analysis.content_items c USING (content_id) WHERE q.content_id <> 'fb:comment:1' ORDER BY 1`
)

// set puts a key into the set and looks its comments here through, as the job in
// internal/app does.
func (b *bench) set(keys ...store.FullKey) {
	b.Helper()
	ctx := context.Background()
	if _, err := b.s.SetFull(ctx, keys, false); err != nil {
		b.Fatal(err)
	}
	sources, _, err := b.s.FullSources(ctx)
	if err != nil {
		b.Fatal(err)
	}
	for _, f := range sources {
		if r, err := b.s.SearchFull(ctx, f, b.now.AddDate(0, 0, -b.job.SetDays), true); err != nil || !r.Done {
			b.Fatal(r, err)
		}
	}
}

func setBench(t *testing.T) *bench {
	b := newBench(t)
	b.s.HoldsGo = true
	b.job.SetDays, b.job.SetPays = 40, func(context.Context) (bool, error) { return true, nil }
	return b
}

// TestSet: the comments of a page that joined the set late are fetched from
// ClickHouse when nobody has read them, for the set's own money; not one of
// another page, one too old, or one that was read or deleted. Each page is
// searched for once.
func TestSet(t *testing.T) {
	defer func(n int) { setBatch = n }(setBatch)
	setBatch = 2
	b := setBench(t)
	// 1 was read and is here; 2 was read long ago and is forgotten here; 3 was
	// deleted; 4 is a month older; 5 is older than the set's days, though it came
	// yesterday; 6 is another page's; 8 and 9 are read now.
	for _, i := range []int{1, 2, 3, 4, 5, 6, 8, 9} {
		it := b.item(fmt.Sprintf("fb:comment:%d", i), fmt.Sprintf("تعليق %d", i))
		switch i {
		case 1:
			it.ReadAs = core.ReadTop
			b.ingest(it)
		case 2:
			b.ch.readings[it.ContentID] = archive.NewStoredReading(1, []byte("x"))
		case 3:
			b.exec(`INSERT INTO analysis.comment_ranks (content_id, post_id, platform, score, counted_at) VALUES ($1, 'fb:post:1', 'facebook', -1, now())`, it.ContentID)
		case 4:
			it.CreatedAt, it.ObservedAt = b.at.AddDate(0, 0, -35), b.at.AddDate(0, 0, -35)
		case 5:
			it.CreatedAt = b.at.AddDate(0, 0, -50)
		case 6:
			it.SourceID, it.ThreadID, it.ParentID = "fb:page:2", "fb:post:2", "fb:post:2"
		}
		b.ch.items[it.ContentID] = it
	}
	b.run(b.job.Set)
	b.want("no set", b.ids(setSearch), "[]")

	b.set(store.FullKey{Kind: store.FullAccount, Key: "fb:page:1"})
	pays := b.job.SetPays
	b.job.SetPays = func(context.Context) (bool, error) { return false, nil }
	b.run(b.job.Set)
	b.want("without money", b.ids(setSearch), "[]")
	b.job.SetPays = pays
	b.exec(`INSERT INTO analysis.full_read_waiting (content_id, source_id, post_id, created_at) VALUES ('fb:comment:7', 'fb:page:1', 'fb:post:1', now())`)
	b.run(b.job.Set)
	b.want("while others of the set wait here", b.ids(setSearch), "[0/0/0/0/false]")
	b.exec(`DELETE FROM analysis.full_read_waiting`)
	b.run(b.job.Set)
	b.want("the search", b.ids(setSearch), "[6/3/0/3/true]")
	b.want("read", b.ids(setQueued), "[fb:comment:4 hot 3/9 fb:comment:8 hot 3/9 fb:comment:9 hot 3/9]")
	b.want("searched for", b.ids(setKeys), "[fb:page:1 1 true]")
	pages := b.ch.pages
	b.run(b.job.Set)
	if b.ch.pages != pages {
		t.Fatal("looked for again")
	}

	// A page of TikTok and a post of the other page join.
	tt := b.item("fb:comment:20", "نص")
	tt.ContentID, tt.Platform, tt.SourceID, tt.ThreadID, tt.ParentID = "tt:comment:20", "tiktok", "tt:account:5", "tt:post:5", "tt:post:5"
	b.ch.items[tt.ContentID] = tt
	post := b.item("fb:comment:0", "منشور")
	post.ContentID, post.Kind, post.SourceID, post.ThreadID, post.ParentID = "fb:post:2", core.KindPost, "fb:page:2", "fb:post:2", ""
	b.ingest(post)
	b.exec(`DELETE FROM analysis.analysis_queue`)
	b.set(store.FullKey{Kind: store.FullAccount, Key: "tt:account:5"}, store.FullKey{Kind: store.FullPost, Key: "fb:post:2"})
	b.run(b.job.Set)
	b.want("the second search", b.ids(setSearch), "[6/3/0/3/true 2/0/0/2/true]")
	b.want("read then", b.ids(setQueued), "[fb:comment:6 hot 3/9 tt:comment:20 hot 3/9]")
	b.want("all searched for", b.ids(setKeys), "[fb:page:1 1 true fb:post:2 2 true tt:account:5 2 true]")
}

// TestSetKnownSince: once the search is done, all comments of the page are known
// here from the set's days on, also those set aside in a piece that had gone.
func TestSetKnownSince(t *testing.T) {
	b := setBench(t)
	b.exec(`INSERT INTO analysis.comment_hold_pieces (piece, checked_at, dropped_at, comments, same, newer, other, missing, moved)
		VALUES ($1, now(), now(), 0, 0, 0, 0, 0, 0)`, b.at.Truncate(24*time.Hour))
	b.set(store.FullKey{Kind: store.FullAccount, Key: "fb:page:1"})
	late := `SELECT (since > now() - interval '2 days')::text FROM analysis.full_read_from`
	b.want("before", b.ids(late), "[true]")
	b.run(b.job.Set)
	b.want("after", b.ids(late), "[false]")
	b.want("the day", b.ids(`SELECT (f.since = s.since)::text FROM analysis.full_read_from f, analysis.full_read_searches s`), "[true]")
}

// TestSetGoesOn: a run ends where the hour's rows do and the next goes on
// there; a page that leaves the set in between ends its search.
func TestSetGoesOn(t *testing.T) {
	defer func(n int) { setBatch = n }(setBatch)
	setBatch = 2
	b := setBench(t)
	b.job.SetDays = 1
	for i := range 5 {
		it := b.item(fmt.Sprintf("fb:comment:%d", i+2), "نص")
		b.ch.items[it.ContentID] = it
	}
	b.set(store.FullKey{Kind: store.FullAccount, Key: "fb:page:1"})
	b.now = b.now.Truncate(time.Hour)
	b.job.Rows = 9 // the first page takes five, and two each for what it gives
	b.run(b.job.Set)
	b.want("the first hour", b.ids(setSearch), "[2/0/0/2/false]")
	for range 4 {
		b.now = b.now.Add(time.Hour)
		b.run(b.job.Set)
	}
	b.want("in the end", b.ids(setSearch), "[5/0/0/5/true]")

	b.set(store.FullKey{Kind: store.FullAccount, Key: "fb:page:3"})
	b.job.hour, b.job.used = b.now, b.job.Rows/2+1 // the rest is for the pieces
	b.run(b.job.Set)
	b.want("begun", b.ids(setSearch), "[5/0/0/5/true 0/0/0/0/false]")
	if _, err := b.s.SetFull(context.Background(), nil, true); err != nil {
		t.Fatal(err)
	}
	b.run(b.job.Set)
	b.want("left", b.ids(setSearch), "[5/0/0/5/true 0/0/0/0/true]")
}
