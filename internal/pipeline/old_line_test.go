package pipeline_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// TestOldLine: old text is paid from money of its own (analysis.history.line).
// It counts against no cap; old text takes nothing from the day's budget while
// the line has money, and waits once the line's day is spent; the order goes
// across a round's steps; the total outlives a restart and the day; once it is
// spent, old text goes on within the day's budget.
func TestOldLine(t *testing.T) {
	ctx := context.Background()
	e := setup(t, func(c *config.Analysis) {
		smallRounds(5)(c)
		c.History.BudgetShare, c.Comments.SampleBudgetShare = 1, 1
	})
	e.s.NewestFirst, e.s.OldFirst = true, 720*time.Hour
	e.p.Budget.Line = config.HistoryLine{DailyUSD: 0.05, TotalUSD: 0.13}
	posts := func(name string, n int, age time.Duration) {
		at := time.Now().UTC().Add(-age).Truncate(time.Second)
		var items []*core.Item
		for i := range n {
			items = append(items, &core.Item{ContentID: fmt.Sprintf("fb:post:%s%d", name, i), Platform: "facebook", Kind: core.KindPost,
				SourceID: fmt.Sprintf("fb:page:%s%d", name, i/10), AuthorKey: []byte{byte(i)}, CreatedAt: at, ObservedAt: at,
				Text: fmt.Sprintf("منشور قصير رقم %d", i), Status: core.StatusVisible, Version: 1})
		}
		e.ingest(t, items...)
	}
	posts("month", 30, 20*24*time.Hour)
	posts("older", 30, 90*24*time.Hour)
	waitingThreads(t, e, "tt", 120, 10, 20*24*time.Hour)
	if _, err := e.s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET lane = 'batch', priority = $1, old_order = CASE WHEN content_id LIKE 'fb:post:%' THEN 1 ELSE 2 END`,
		core.PriorityHistory); err != nil {
		t.Fatal(err)
	}
	waitingThreads(t, e, "yt", 5, 10, 3*time.Hour)
	free := func() {
		t.Helper()
		if _, err := e.s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET not_before = now()`); err != nil {
			t.Fatal(err)
		}
	}
	line := func() (today, total float64) {
		t.Helper()
		today, total, err := e.s.LineSpend(ctx, store.LineOld, e.s.DayStart(time.Now()))
		if err != nil {
			t.Fatal(err)
		}
		return today, total
	}
	sentLike := func(like string) int {
		t.Helper()
		return e.count(t, `SELECT count(*) FROM analysis.analysis_queue WHERE request_id IS NOT NULL AND content_id LIKE $1`, like)
	}

	by := round(t, e)
	if by["yt"] == 0 || by["fb"]+by["tt"] != 0 || sent(t, e, "yt") != 50 {
		t.Fatalf("the day's budget paid %v and %d live comments went, want the live ones alone", by, sent(t, e, "yt"))
	}
	today, _ := line()
	if today < 0.045 || today > 0.05 {
		t.Fatalf("the line paid $%.4f, want its amount for the day (0.05)", today)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.provider_requests r, unnest(r.content_ids) id WHERE r.old_line AND id LIKE 'yt:%'`); n != 0 {
		t.Fatalf("the line paid %d live comments", n)
	}
	if month, older, tt := sentLike("fb:post:month%"), sentLike("fb:post:older%"), sent(t, e, "tt"); month != 30 || older != 0 || tt == 0 {
		t.Fatalf("sent %d posts of the last month, %d older ones and %d comments of the month; want all 30, 0 and some", month, older, tt)
	}
	if spend, err := e.s.SpendByRoute(ctx, e.s.DayStart(time.Now())); err != nil || len(spend) != 1 || spend[0].Counted > by["yt"]+1e-9 {
		t.Fatalf("the budget counts %+v (%v), want the live comments' $%.4f alone", spend, err, by["yt"])
	}
	if held := e.count(t, `SELECT count(*) FROM analysis.analysis_queue WHERE request_id IS NULL AND lease_until IS NOT NULL`); held != 0 {
		t.Fatalf("%d items still claimed though no request carries them", held)
	}

	// The day's amount is spent: old text waits, though the budget has room.
	free()
	n := sent(t, e, "tt")
	round(t, e)
	if again, _ := line(); again != today || sent(t, e, "tt") != n {
		t.Fatalf("a second round brought the line from $%.4f to $%.4f and %d comments to %d", today, again, n, sent(t, e, "tt"))
	}

	// The next day, after a restart: a second day's amount, counted on from
	// the first. What is left of the total then is less than lineEnd.
	if _, err := e.s.DB.Exec(ctx, `UPDATE analysis.provider_requests SET created_at = created_at - interval '1 day'`); err != nil {
		t.Fatal(err)
	}
	e.p.Budget = &pipeline.Budget{Store: e.s, RouteUSD: e.p.Budget.RouteUSD, SampleShare: 1, HistoryShare: 1, Line: e.p.Budget.Line}
	free()
	if by = round(t, e); by["fb"]+by["tt"] != 0 {
		t.Fatalf("the day's budget paid %v for old text while the line had money", by)
	}
	if day, total := line(); day <= 0 || total <= today || total > 0.13 || 0.13-total >= 0.05 {
		t.Fatalf("the line paid $%.4f on the second day and $%.4f in all, want a second day of 0.05", day, total)
	}

	// The total is spent: it stops, and old text goes on as before.
	_, total := line()
	free()
	if by = round(t, e); by["fb"]+by["tt"] == 0 {
		t.Fatal("with the line's total spent, old text no longer goes on within the budget")
	}
	if _, after := line(); after != total {
		t.Fatalf("the line went on past its total: $%.4f, then $%.4f", total, after)
	}

	// A higher total goes on where it stopped.
	e.p.Budget.Line.TotalUSD = 0.3
	if left, err := e.p.Budget.LineLeft(ctx, store.LineOld); err != nil || left <= 0 {
		t.Fatalf("with a higher total $%.4f open, %v", left, err)
	}
}

// TestOldLineByTheHour: with the caps opened hour by hour, so is the line's
// amount for the day; off, or without a total, it has nothing.
func TestOldLineByTheHour(t *testing.T) {
	ctx := context.Background()
	e := setup(t, func(c *config.Analysis) {
		c.Budget.Spread = config.BudgetSpread{Enabled: true, LateFrom: 22 * time.Hour}
	})
	at := clock(e)
	left := func() float64 {
		t.Helper()
		v, err := e.p.Budget.LineLeft(ctx, store.LineOld)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	at(time.Minute)
	for _, l := range []config.HistoryLine{{}, {DailyUSD: 24}, {TotalUSD: 100}} {
		if e.p.Budget.Line = l; left() != 0 {
			t.Fatalf("%+v: $%.2f open, want none", l, left())
		}
	}
	e.p.Budget.Line = config.HistoryLine{DailyUSD: 24, TotalUSD: 100}
	if v := left(); v != 1 {
		t.Fatalf("first hour: $%.2f open, want 1", v)
	}
	if at(5*time.Hour + time.Minute); left() != 6 {
		t.Fatalf("sixth hour: $%.2f open, want 6", left())
	}
	if e.p.Budget.Line.TotalUSD = 4; left() != 4 {
		t.Fatalf("a total of 4: $%.2f open", left())
	}
	e.p.Budget.AddLine(store.LineOld, 3.96)
	if pays, err := e.p.Budget.LinePays(ctx, store.LineOld); err != nil || pays || left() != 0 {
		t.Fatalf("4 cents left of the total: pays %v, $%.2f open, %v", pays, left(), err)
	}
	if pipeline.LineState(0.04) == "" || pipeline.LineState(1) != "" {
		t.Fatal("the line's state in words")
	}
}
