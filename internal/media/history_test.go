package media_test

import (
	"context"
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
