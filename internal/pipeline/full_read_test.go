package pipeline_test

import (
	"context"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// TestPlanFull: a new comment of the set read in full is read, in its route's
// lane; an old one is marked and stays with what else says whether it is read;
// a comment outside the set, and with the switch off every one, is as before.
func TestPlanFull(t *testing.T) {
	keys := []store.FullKey{{Kind: store.FullAccount, Key: "tt:account:1"}, {Kind: store.FullPost, Key: "tt:post:7"}}
	comment := func(source, post string, age time.Duration) *core.Item {
		now := time.Now().UTC()
		return &core.Item{ContentID: "tt:comment:1", Platform: "tiktok", Kind: core.KindComment, SourceID: source, ThreadID: post, ParentID: post,
			CreatedAt: now.Add(-age), ObservedAt: now, Text: "نص عادي", Status: core.StatusVisible}
	}
	for _, on := range []bool{true, false} {
		e := setup(t, func(c *config.Analysis) { c.Comments.Full.Enabled = on })
		if _, err := e.s.SetFull(context.Background(), keys, false); err != nil {
			t.Fatal(err)
		}
		for name, x := range map[string]struct {
			it       *core.Item
			read     string
			full     bool
			priority int
		}{
			"under an account's post": {comment("tt:account:1", "tt:post:1", time.Hour), core.ReadHot, true, core.PriorityNormal},
			"under a chosen post":     {comment("tt:account:2", "tt:post:7", time.Hour), core.ReadHot, true, core.PriorityNormal},
			"an old one":              {comment("tt:account:1", "tt:post:1", 200*time.Hour), "", true, core.PriorityHistory},
			"another":                 {comment("tt:account:2", "tt:post:8", time.Hour), "", false, core.PriorityNormal},
		} {
			if !on {
				x.read, x.full = "", false
			}
			if pl := e.p.Plan(x.it); pl.Read != x.read || pl.Full != x.full || pl.Lane != core.LaneBatch || pl.Priority != x.priority {
				t.Errorf("on %v, %s: %+v", on, name, pl)
			}
		}
	}
}

// TestPlanPostOfTheSet: a post of an account read in full concerns a client,
// so it waits for its files only as long as such a post does.
func TestPlanPostOfTheSet(t *testing.T) {
	for _, on := range []bool{true, false} {
		e := setup(t, func(c *config.Analysis) {
			c.Comments.Full.Enabled, c.MediaContext.Posts, c.MediaContext.Wait = on, true, 36*time.Hour
		})
		if _, err := e.s.SetFull(context.Background(), []store.FullKey{{Kind: store.FullAccount, Key: "tt:account:1"}}, false); err != nil {
			t.Fatal(err)
		}
		for source, want := range map[string]bool{"tt:account:1": on, "tt:account:2": false} {
			it := post()
			it.SourceID, it.Text = source, "نص عادي"
			if pl := e.p.Plan(it); pl.Client != want {
				t.Errorf("on %v, %s: %+v", on, source, pl)
			}
		}
	}
}

// TestFullLine: the set's old comments are paid from money of their own. It
// counts against no cap and not as the line for old text; new comments go
// first; its amount for the day and its total stop it.
func TestFullLine(t *testing.T) {
	ctx := context.Background()
	e := setup(t, func(c *config.Analysis) {
		smallRounds(5)(c)
		// Room for every claimed thread's others: the comments are all of one
		// time, so how many threads a claim of 100 touches is up to chance.
		c.Batch.TopUpItems = 1000
		c.History.BudgetShare, c.Comments.SampleBudgetShare = 1, 1
	})
	e.s.NewestFirst, e.s.OldFirst = true, 720*time.Hour
	e.p.Budget.Full = config.HistoryLine{DailyUSD: 0.05, TotalUSD: 0.13}
	waitingThreads(t, e, "tt", 120, 10, 20*24*time.Hour)
	waitingThreads(t, e, "ig", 10, 10, 20*24*time.Hour)
	if _, err := e.s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET lane = 'batch', priority = $1,
		old_order = CASE WHEN content_id LIKE 'tt:%' THEN $2 ELSE 2 END`, core.PriorityHistory, core.OldFull); err != nil {
		t.Fatal(err)
	}
	waitingThreads(t, e, "yt", 5, 10, 3*time.Hour)
	paid := func(line store.Line) float64 {
		t.Helper()
		_, total, err := e.s.LineSpend(ctx, line, e.s.DayStart(time.Now()))
		if err != nil {
			t.Fatal(err)
		}
		return total
	}

	by := round(t, e)
	if by["yt"] == 0 || by["ig"] == 0 || by["tt"] != 0 {
		t.Fatalf("the day's budget paid %v, want the new comments and the other old ones, and none of the set's", by)
	}
	first := paid(store.LineFull)
	if first < 0.045 || first > 0.05 || paid(store.LineOld) != 0 {
		t.Fatalf("the set's line paid $%.4f and that for old text $%.4f, want 0.05 and 0", first, paid(store.LineOld))
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.provider_requests r, unnest(r.content_ids) id WHERE r.full_line AND id NOT LIKE 'tt:%'`); n != 0 {
		t.Fatalf("the line paid for %d others", n)
	}
	if n := e.count(t, `SELECT count(*) FROM (SELECT 1 FROM analysis.provider_requests r WHERE full_line AND cardinality(content_ids) < 10) x`); n != 0 {
		t.Fatalf("%d of its requests aren't full", n)
	}
	free := func() { // what a round gave back waits a little
		t.Helper()
		if _, err := e.s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET not_before = now()`); err != nil {
			t.Fatal(err)
		}
	}
	n := sent(t, e, "tt")
	free()
	if round(t, e); sent(t, e, "tt") != n {
		t.Fatal("it went on past its amount for the day")
	}
	// The next day: as far as the total goes.
	if _, err := e.s.DB.Exec(ctx, `UPDATE analysis.provider_requests SET created_at = created_at - interval '1 day'`); err != nil {
		t.Fatal(err)
	}
	e.p.Budget = &pipeline.Budget{Store: e.s, RouteUSD: e.p.Budget.RouteUSD, SampleShare: 1, HistoryShare: 1,
		Full: config.HistoryLine{DailyUSD: 1, TotalUSD: 0.13}}
	free()
	round(t, e)
	total := paid(store.LineFull)
	if total > 0.13 || total < 0.08 || sent(t, e, "tt") <= n || sent(t, e, "tt") == 1200 {
		t.Fatalf("the line paid $%.4f in all of its 0.13, and %d comments went after %d", total, sent(t, e, "tt"), n)
	}
	if pays, err := e.p.Budget.LinePays(ctx, store.LineFull); err != nil || pays {
		t.Fatalf("with its total spent the line pays: %v (%v)", pays, err)
	}
	if held := e.count(t, `SELECT count(*) FROM analysis.analysis_queue WHERE request_id IS NULL AND lease_until IS NOT NULL`); held != 0 {
		t.Fatalf("%d items still claimed though no request carries them", held)
	}
}
