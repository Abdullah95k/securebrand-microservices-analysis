package media_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// TestWorkerHistoryWaits: once half of the image route's cap is spent, an
// old post's picture, and an old comment's that is held unread, go back for
// an hour without counting a try and before anything is fetched or bought; a
// new post's goes on. Under half they are all analysed.
func TestWorkerHistoryWaits(t *testing.T) {
	st, w, fp, objs := setupWith(t, func(c *config.Analysis) {
		c.Budget.DailyUSD = 10
		c.Comments.SampleShare = 1
		c.History.After, c.History.BudgetShare = 72*time.Hour, 0.5
		rc := c.Routes[core.RouteImage]
		rc.DailyUSD = 2
		c.Routes[core.RouteImage] = rc
	})
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	item := func(id, kind string, age time.Duration) *core.Item {
		return &core.Item{ContentID: id, Platform: "tiktok", Kind: kind, SourceID: "tt:account:1", ThreadID: "tt:post:old",
			CreatedAt: now.Add(-age), ObservedAt: now, Text: "نص", Status: core.StatusVisible, Version: 1}
	}
	const day = 24 * time.Hour
	if _, err := st.Ingest(ctx, []*core.Item{item("tt:post:old", core.KindPost, 40*day), item("tt:post:new", core.KindPost, day)}, w.P.Plan); err != nil {
		t.Fatal(err)
	}
	// A comment outside the sample: kept unread, its time known.
	st.CommentShare, st.CommentTop = 1e-9, 50
	if _, err := st.Ingest(ctx, []*core.Item{item("tt:comment:held", core.KindComment, 10*day)}, func(*core.Item) store.Plan {
		return store.Plan{Route: core.RouteComment, Lane: core.LaneBatch, Priority: core.PriorityHistory}
	}); err != nil {
		t.Fatal(err)
	}
	cnt := &counting{objects: objs}
	w.Objects = cnt
	owners := map[string]string{"new": "tt:post:new", "old": "tt:post:old", "held": "tt:comment:held"}
	var jobs []*core.MediaJob
	for id, owner := range owners {
		j := contractJob(id, "content", "", 72*time.Hour)
		j.OwnerContentID = owner
		objs["b/"+id] = pngBytes(t, 100+len(id), 100)
		jobs = append(jobs, j)
	}
	if _, err := st.InsertMediaJobs(ctx, jobs, "analysis"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.P.Budget.Exhausted(ctx, core.RouteImage); err != nil { // reads today's spend
		t.Fatal(err)
	}
	w.P.Budget.Add(core.RouteImage, 1)
	for range owners {
		if _, err := w.Once(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if state, _, _ := due(t, st, "new"); state != "done" {
		t.Fatalf("the new post's picture is %s, want done", state)
	}
	for _, id := range []string{"old", "held"} {
		if state, tries, in := due(t, st, id); state != "pending" || tries != 0 || in < 50*time.Minute || in > time.Hour+time.Minute {
			t.Fatalf("%s: %s, %d tries, due in %v; want pending, no try, due in an hour", id, state, tries, in)
		}
	}
	if cnt.fetches != 1 || fp.Calls() != 1 {
		t.Fatalf("%d fetched, %d bought, want the new post's only", cnt.fetches, fp.Calls())
	}

	w.P.Budget.Add(core.RouteImage, -1)
	if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET not_before = now()`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := w.Once(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"old", "held"} {
		if state, _, _ := due(t, st, id); state != "done" {
			t.Fatalf("under half of the cap %s is %s, want done", id, state)
		}
	}
}

// TestAccountPictureWaitsForItsFirstPost: a profile picture that arrives
// before its account's first post waits media.monitored_wait without counting
// a try or being acknowledged; with a post stored by then it is analysed, and
// without one (a commenter's) it is skipped as before.
func TestAccountPictureWaitsForItsFirstPost(t *testing.T) {
	st, w, _, objs := setupWith(t, func(c *config.Analysis) { c.Media.MonitoredWait = 2 * time.Hour })
	ctx := context.Background()
	mon, other := contractJob("mon", "profile_picture", "", 72*time.Hour), contractJob("other", "profile_picture", "", 72*time.Hour)
	mon.OwnerContentID = "tt:account:1"
	other.OwnerContentID, other.SourceID = "tt:account:2", "tt:account:2"
	objs["b/mon"], objs["b/other"] = pngBytes(t, 200, 200), pngBytes(t, 210, 200)
	if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{mon, other}, "analysis"); err != nil {
		t.Fatal(err)
	}
	both := func() {
		t.Helper()
		for range 2 {
			if _, err := w.Once(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	both()
	for _, id := range []string{"mon", "other"} {
		if state, tries, in := due(t, st, id); state != "pending" || tries != 0 || in < 119*time.Minute || in > 121*time.Minute {
			t.Fatalf("%s: %s, %d tries, due in %v; want pending, no try, due in 2 hours", id, state, tries, in)
		}
	}
	if a := contractAcks(t, st); len(a) != 0 {
		t.Fatalf("acknowledged while waiting: %v", a)
	}
	ingestPost(t, st, w.P.Plan, "tt:post:1", "") // tt:account:1's first post
	if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET received_at = now() - interval '121 minutes', not_before = now()`); err != nil {
		t.Fatal(err)
	}
	both()
	for id, want := range map[string]string{"mon": "done", "other": "skipped"} {
		if state, _, _ := due(t, st, id); state != want {
			t.Errorf("%s: %s, want %s", id, state, want)
		}
	}
}

// TestPagesPicturesFirst: with media.pages_first a page's own picture, which
// came before its first post and has waited its two hours, goes before the
// commenters' newer ones once that post is stored. Without it, it stays
// behind them.
func TestPagesPicturesFirst(t *testing.T) {
	for _, on := range []bool{true, false} {
		t.Run(fmt.Sprintf("on=%v", on), func(t *testing.T) {
			st, w, _, objs := setupWith(t, func(c *config.Analysis) {
				c.Media.MonitoredWait, c.Media.RecentFirst, c.Media.PagesFirst = 2*time.Hour, 6*time.Hour, on
			})
			st.PagesFirst = on
			ctx := context.Background()
			ids := []string{"page", "c1", "c2", "c3"}
			for i, id := range ids {
				j := contractJob(id, "profile_picture", "", 72*time.Hour)
				account := fmt.Sprintf("tt:account:%d", i+1)
				j.OwnerContentID, j.SourceID = account, account
				objs["b/"+id] = pngBytes(t, 200+i, 200)
				if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{j}, "analysis"); err != nil {
					t.Fatal(err)
				}
			}
			for range ids { // each is looked at once, and waits for its account
				if _, err := w.Once(ctx); err != nil {
					t.Fatal(err)
				}
			}
			// The page's picture is the oldest; the commenters' two hours are over.
			if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET received_at = now() - interval '121 minutes',
				not_before = now() WHERE media_id <> 'page'`); err != nil {
				t.Fatal(err)
			}
			if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET received_at = now() - interval '5 hours' WHERE media_id = 'page'`); err != nil {
				t.Fatal(err)
			}
			ingestPost(t, st, w.P.Plan, "tt:post:first", "") // tt:account:1's first post
			if _, err := w.Once(ctx); err != nil {
				t.Fatal(err)
			}
			want := map[bool]string{true: "done", false: "pending"}[on]
			if state, _, _ := due(t, st, "page"); state != want {
				t.Fatalf("after one claim the page's picture is %s, want %s", state, want)
			}
		})
	}
}

// TestNewFilesBeforeOldOnes: with media.recent_first, an old post's picture
// is marked at its first look and goes after the new posts' pictures, also
// one that has waited longer than recent_first; and it is analysed, once
// nothing new is due. With media.deadline_old, an old post's picture near its
// deadline has its part of deadline_share's claims.
func TestNewFilesBeforeOldOnes(t *testing.T) {
	t.Run("new first", func(t *testing.T) { newFilesBeforeOldOnes(t, false, "new", "old-due", "old-now") })
	t.Run("old ones near their deadline too", func(t *testing.T) { newFilesBeforeOldOnes(t, true, "old-due", "new", "old-now") })
}

func newFilesBeforeOldOnes(t *testing.T, deadlineOld bool, want ...string) {
	st, w, _, objs := setupWith(t, func(c *config.Analysis) {
		c.Media.DeadlineOld = deadlineOld
		c.Budget.DailyUSD = 10
		c.Media.RecentFirst, c.Media.DeadlineShare, c.Media.DeadlineWithin = 6*time.Hour, 0.5, 12*time.Hour
		c.History.After, c.History.BudgetShare = 72*time.Hour, 0.5
	})
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	var items []*core.Item
	for id, age := range map[string]time.Duration{"tt:post:old": 40 * 24 * time.Hour, "tt:post:new": 60 * time.Hour} {
		items = append(items, &core.Item{ContentID: id, Platform: "tiktok", Kind: core.KindPost, SourceID: "tt:account:1", ThreadID: id,
			CreatedAt: now.Add(-age), ObservedAt: now, Text: "نص", Status: core.StatusVisible, Version: 1})
	}
	if _, err := st.Ingest(ctx, items, w.P.Plan); err != nil {
		t.Fatal(err)
	}
	// Two old posts' pictures: one just announced, one due in an hour. The
	// new post's picture was announced 20 hours ago.
	for i, f := range []struct {
		id, owner string
		ago, left time.Duration
	}{{"old-now", "tt:post:old", 0, 72 * time.Hour}, {"old-due", "tt:post:old", 71 * time.Hour, time.Hour}, {"new", "tt:post:new", 20 * time.Hour, 52 * time.Hour}} {
		j := contractJob(f.id, "content", "", f.left)
		j.OwnerContentID = f.owner
		objs["b/"+f.id] = pngBytes(t, 100+i, 100)
		if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{j}, "analysis"); err != nil {
			t.Fatal(err)
		}
		if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET received_at = now() - make_interval(secs => $2) WHERE media_id = $1`,
			f.id, f.ago.Seconds()); err != nil {
			t.Fatal(err)
		}
	}
	var order []string
	for range 5 { // two first looks, three analyses
		if n, err := w.Once(ctx); err != nil || n != 1 {
			t.Fatalf("%d jobs (%v) after %v", n, err, order)
		}
		for _, id := range []string{"old-now", "old-due", "new"} {
			if state, _, _ := due(t, st, id); state == "done" && !slices.Contains(order, id) {
				order = append(order, id)
			}
		}
	}
	if !slices.Equal(order, want) {
		t.Fatalf("analysed in the order %v, want %v", order, want)
	}
	var marked int
	if err := st.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.media_jobs WHERE history AND media_id LIKE 'old-%'`).Scan(&marked); err != nil || marked != 2 {
		t.Fatalf("%d marked as history (%v), want the two old ones", marked, err)
	}
}

// TestDeletedWhileWaiting: a file past its deadline whose collector deleted
// it is closed as gone, although the budget is spent; one still there goes on
// waiting, and nothing is bought.
func TestDeletedWhileWaiting(t *testing.T) {
	st, w, fp, objs := setupWith(t, func(c *config.Analysis) { c.Budget.DailyUSD = 1 })
	ctx := context.Background()
	objs["b/there"] = pngBytes(t, 100, 100)
	past := func(id string) *core.MediaJob { return contractJob(id, "content", "", -time.Hour) }
	if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{past("there"), past("deleted")}, "analysis"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.P.Budget.Exhausted(ctx, core.RouteImage); err != nil { // reads today's spend
		t.Fatal(err)
	}
	w.P.Budget.Add(core.RouteImage, 1)
	for range 2 {
		if _, err := w.Once(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for id, want := range map[string]string{"there": "pending", "deleted": "failed"} {
		if state, _, _ := due(t, st, id); state != want {
			t.Errorf("%s: %s, want %s", id, state, want)
		}
	}
	if fp.Calls() != 0 {
		t.Errorf("%d calls bought with the budget spent", fp.Calls())
	}
}
