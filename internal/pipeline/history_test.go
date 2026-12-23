package pipeline_test

import (
	"context"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// TestPlanHistory: an item published more than history.after before its
// collector saw it is history, whatever the collector's mark, the account's
// tier or the names in it; its age is counted to when it was seen, not to
// when it is planned (a held comment is read days later).
func TestPlanHistory(t *testing.T) {
	hot := func(c *config.Analysis) {
		c.Urgent.HotAccounts = []string{"fb:page:hot"}
		c.Urgent.TrackedEntities = true
	}
	e := setup(t, hot)
	e.p.SetEntities(brandRegistry())
	now := time.Now().UTC()
	item := func(kind, source, text string, age time.Duration, seen time.Time) *core.Item {
		from := seen
		if from.IsZero() {
			from = now
		}
		return &core.Item{ContentID: "fb:x:1", Platform: "facebook", Kind: kind, SourceID: source, ThreadID: "fb:post:1",
			CreatedAt: from.Add(-age), ObservedAt: seen, Text: text, Status: core.StatusVisible}
	}
	const day = 24 * time.Hour
	for _, tc := range []struct {
		name     string
		it       *core.Item
		lane     string
		priority int
		read     string
	}{
		{"a post of 40 days", item(core.KindPost, "fb:page:1", "منشور", 40*day, now), core.LaneBatch, core.PriorityHistory, core.ReadPost},
		{"a post of 2 days", item(core.KindPost, "fb:page:1", "منشور", 2*day, now), core.LaneBatch, core.PriorityNormal, core.ReadPost},
		{"an old post of a hot account", item(core.KindPost, "fb:page:hot", "منشور", 4*day, now), core.LaneBatch, core.PriorityHistory, core.ReadPost},
		{"a new post of a hot account", item(core.KindPost, "fb:page:hot", "منشور", day, now), core.LaneRealtime, core.PriorityUrgent, core.ReadPost},
		{"an old comment naming a brand", item(core.KindComment, "fb:page:1", "شبكة زين العراق", 4*day, now), core.LaneBatch, core.PriorityHistory, core.ReadBrand},
		{"seen at once, planned a week later", item(core.KindComment, "fb:page:1", "تعليق", time.Hour, now.Add(-7*day)), core.LaneBatch, core.PriorityNormal, ""},
		{"when it was seen isn't known", item(core.KindPost, "fb:page:1", "منشور", 4*day, time.Time{}), core.LaneBatch, core.PriorityHistory, core.ReadPost},
	} {
		if pl := e.p.Plan(tc.it); pl.Lane != tc.lane || pl.Priority != tc.priority || pl.Read != tc.read {
			t.Errorf("%s: %s at %d, read %q; want %s at %d, read %q", tc.name, pl.Lane, pl.Priority, pl.Read, tc.lane, tc.priority, tc.read)
		}
	}

	// after 0: only the collector's mark counts.
	off := setup(t, func(c *config.Analysis) { hot(c); c.History.After = 0 })
	old := item(core.KindPost, "fb:page:1", "منشور", 40*day, now)
	if pl := off.p.Plan(old); pl.Priority != core.PriorityNormal {
		t.Errorf("after 0: an old post at priority %d", pl.Priority)
	}
	old.Backfill = true
	if pl := off.p.Plan(old); pl.Priority != core.PriorityHistory {
		t.Errorf("after 0: a marked backfill at priority %d", pl.Priority)
	}
}

// TestBudgetHistoryShare: history is sent up to its share of the route's own
// cap, whatever the other routes spend, up to its share of the day's when
// the route has no cap, and never while the sample waits.
func TestBudgetHistoryShare(t *testing.T) {
	ctx := context.Background()
	e := setup(t, func(c *config.Analysis) {
		c.Budget.DailyUSD = 10
		c.Comments.SampleShare = 0.1
		c.Comments.SampleBudgetShare = 0.8
		c.History.BudgetShare = 0.5
		rc := c.Routes[core.RoutePost]
		rc.DailyUSD = 2
		c.Routes[core.RoutePost] = rc
	})
	waits := func(route string, want bool, when string) {
		t.Helper()
		if got, err := e.p.Budget.HistoryWaits(ctx, route); err != nil || got != want {
			t.Fatalf("%s: history waits on %s: %v (%v), want %v", when, route, got, err, want)
		}
	}
	waits(core.RoutePost, false, "nothing spent")
	e.p.Budget.Add(core.RoutePost, 0.99)
	waits(core.RoutePost, false, "under half of the route's cap")
	e.p.Budget.Add(core.RoutePost, 0.02)
	waits(core.RoutePost, true, "at half of the route's cap")
	waits(core.RouteImage, false, "at half of another route's cap")
	e.p.Budget.Add(core.RouteImage, 4)
	waits(core.RouteImage, true, "no cap of its own, half of the day's spent")

	other := setup(t, func(c *config.Analysis) {
		c.Budget.DailyUSD = 10
		c.Comments.SampleShare = 0.1
		c.Comments.SampleBudgetShare = 0.8
		c.History.BudgetShare = 0.5
		rc := c.Routes[core.RoutePost]
		rc.DailyUSD = 2
		c.Routes[core.RoutePost] = rc
	})
	e = other
	waits(core.RoutePost, false, "nothing spent")
	e.p.Budget.Add(core.RouteImage, 7.9)
	waits(core.RoutePost, false, "others spent, the sample still sent")
	e.p.Budget.Add(core.RouteImage, 0.2)
	waits(core.RoutePost, true, "80% of the day spent: the sample waits, so history does")

	e = setup(t, func(c *config.Analysis) { c.Budget.DailyUSD, c.Comments.SampleShare, c.History.BudgetShare = 10, 1, 1 })
	e.p.Budget.Add(core.RoutePost, 9)
	waits(core.RoutePost, false, "share 1: no reserve")
}

// TestHistoryLeavesHalfTheCap: with half of the post route's cap spent, a
// round sends the new post and leaves the old one, which has waited longer,
// in the queue; under half it goes too, behind the new one.
func TestHistoryLeavesHalfTheCap(t *testing.T) {
	e := setup(t, func(c *config.Analysis) {
		c.Budget.DailyUSD = 10
		c.History.BudgetShare = 0.5
		for _, r := range []string{core.RoutePost, core.RouteComment} {
			rc := c.Routes[r]
			rc.DailyUSD = 2
			c.Routes[r] = rc
		}
	})
	ctx := context.Background()
	old, live := post(), post()
	old.ContentID, old.CreatedAt = "fb:post:old", at.Add(-40*24*time.Hour)
	live.ContentID = "fb:post:live"
	e.ingest(t, old, live)
	if _, err := e.s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET enqueued_at = now() - interval '5 hours' WHERE content_id = 'fb:post:old'`); err != nil {
		t.Fatal(err)
	}
	sent := func(id string) bool {
		t.Helper()
		return e.count(t, `SELECT count(*) FROM analysis.analysis_queue WHERE content_id = $1 AND request_id IS NOT NULL`, id) == 1
	}
	if _, err := e.p.Budget.Exhausted(ctx, core.RoutePost); err != nil { // reads today's spend
		t.Fatal(err)
	}
	e.p.Budget.Add(core.RoutePost, 1)
	e.p.Budget.Add(core.RouteComment, 1)
	if err := e.p.SubmitBatches(ctx); err != nil {
		t.Fatal(err)
	}
	if !sent("fb:post:live") || sent("fb:post:old") {
		t.Fatalf("at half of the cap: live sent %v, old sent %v; want only the live post", sent("fb:post:live"), sent("fb:post:old"))
	}
	e.p.Budget.Add(core.RoutePost, -0.9)
	e.p.Budget.Add(core.RouteComment, -0.9)
	if err := e.p.SubmitBatches(ctx); err != nil {
		t.Fatal(err)
	}
	if !sent("fb:post:old") {
		t.Fatal("under half of the cap the old post wasn't sent")
	}
}
