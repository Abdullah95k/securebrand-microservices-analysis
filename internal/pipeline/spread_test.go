package pipeline_test

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// spreadCaps are production's caps of 25 Dec 2026, opened hour by hour.
func spreadCaps(c *config.Analysis) {
	c.Budget.DailyUSD, c.Budget.UrgentExempt = 10, false
	c.Budget.Spread = config.BudgetSpread{Enabled: true, LateFrom: 22 * time.Hour, UrgentShare: 0.1}
	c.Comments.SampleShare, c.Comments.SampleBudgetShare, c.History.BudgetShare = 0.1, 0.8, 0.5
	c.Embed.Enabled, c.Embed.Provider, c.Embed.DailyUSD = true, "openai", 2
	for route, usd := range map[string]float64{core.RouteComment: 2.6, core.RoutePost: 2, core.RouteImage: 2, core.RouteVideo: 1.3} {
		r := c.Routes[route]
		r.DailyUSD = usd
		c.Routes[route] = r
	}
}

// clock sets the budget's time of day.
func clock(e *env) func(sinceMidnight time.Duration) {
	day, at := e.s.DayStart(time.Now()), time.Duration(0)
	e.p.Budget.SetClock(func() time.Time { return day.Add(at) })
	return func(d time.Duration) { at = d }
}

// spend records an answered request's cost on a route today.
func spend(t *testing.T, e *env, route string, usd float64) {
	t.Helper()
	if _, err := e.s.DB.Exec(context.Background(), `INSERT INTO analysis.provider_requests (request_id, route, lane, provider, model, items, status, cost_usd)
		VALUES (gen_random_uuid(), $1, 'batch', 'p', 'm', 1, 'done', $2)`, route, usd); err != nil {
		t.Fatal(err)
	}
	e.p.Budget.Add(route, usd)
}

// open is the most a request of the route and priority may cost now, to a
// hundredth of a cent.
func open(t *testing.T, b *pipeline.Budget, route string, pri int) float64 {
	t.Helper()
	lo, hi := 0.0, 20.0
	for hi-lo > 0.0001 {
		mid := (lo + hi) / 2
		ok, err := b.AllowAt(context.Background(), route, mid, pri)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			lo = mid
		} else {
			hi = mid
		}
	}
	return lo
}

// TestSpreadOpensByTheHour: what a route may spend, by the hour and the
// priority, and what it may take over from the others late in the day.
func TestSpreadOpensByTheHour(t *testing.T) {
	e := setup(t, spreadCaps)
	at := clock(e)
	want := func(when, route string, pri int, usd float64) {
		t.Helper()
		if got := open(t, e.p.Budget, route, pri); math.Abs(got-usd) > 0.001 {
			t.Errorf("%s: %s at priority %d may spend $%.4f, want $%.4f", when, route, pri, got, usd)
		}
	}
	const hour = 2.6 / 24
	at(5 * time.Minute)
	want("00:05", core.RouteComment, core.PriorityUrgent, hour)
	want("00:05", core.RouteComment, core.PriorityNormal, 0.9*hour)
	want("00:05", core.RouteComment, core.PriorityBackground, 0.8*hour)
	want("00:05", core.RouteComment, core.PriorityHistory, 0.5*hour)
	want("00:05", core.RouteImage, core.PriorityNormal, 2.0/24)
	// The daily jobs run on their whole line.
	want("00:05", core.RouteKeywords, core.PriorityNormal, 10)

	// What urgent items will cost is kept from the rest, not from them.
	e.p.Budget.KeepForUrgent(core.RouteComment, 0.05)
	want("urgent waiting", core.RouteComment, core.PriorityUrgent, hour)
	want("urgent waiting", core.RouteComment, core.PriorityNormal, 0.9*hour-0.05)
	e.p.Budget.KeepForUrgent(core.RouteComment, 0)

	// The hour's part is spent: nothing until the next hour, which also
	// has what this one left.
	spend(t, e, core.RouteComment, 0.9*hour)
	want("00:05, spent", core.RouteComment, core.PriorityNormal, 0)
	if spent, err := e.p.Budget.Exhausted(context.Background(), core.RouteComment); err != nil || !spent {
		t.Fatalf("exhausted %v, %v", spent, err)
	}
	if d := e.p.Budget.Wait(core.RouteComment, 10*time.Minute); d != 10*time.Minute {
		t.Fatalf("at 00:05 held work waits %v", d)
	}
	at(59 * time.Minute)
	if d := e.p.Budget.Wait(core.RouteComment, 10*time.Minute); d != time.Minute+time.Second {
		t.Fatalf("at 00:59 held work waits %v, want until the hour opens", d)
	}
	at(time.Hour)
	want("01:00", core.RouteComment, core.PriorityNormal, 0.9*hour)
	at(3 * time.Hour)
	want("03:00", core.RouteComment, core.PriorityNormal, 2.7*hour)
	want("03:00", core.RouteComment, core.PriorityHistory, 1.1*hour)

	// 22:00 (late_from): comments had spent all that new ones may, posts,
	// images and embeddings what had opened, videos 0.2 of 1.3.
	spend(t, e, core.RouteComment, (22*0.9-0.9)*hour)
	spend(t, e, core.RoutePost, 2.0*22/24)
	spend(t, e, core.RouteImage, 2.0*22/24)
	spend(t, e, core.RouteEmbed, 2.0*22/24)
	spend(t, e, core.RouteVideo, 0.2)
	total := 22*0.9*hour + 3*2.0*22/24 + 0.2
	at(22*time.Hour - time.Second)
	want("21:59", core.RouteComment, core.PriorityNormal, 0)
	want("21:59", core.RouteComment, core.PriorityUrgent, 2.2*hour)
	at(22 * time.Hour)
	want("22:00", core.RouteComment, core.PriorityNormal, 10*22.0/24-total)
	want("22:00", core.RoutePost, core.PriorityNormal, 10*22.0/24-total)
	want("22:00", core.RouteEmbed, core.PriorityNormal, 2.0/24)
	want("22:00", core.RouteImage, core.PriorityNormal, 2.0/24)
	want("22:00", core.RouteComment, core.PriorityHistory, 2.2*hour)
	at(23 * time.Hour)
	want("23:00", core.RouteImage, core.PriorityNormal, 10*23.0/24-total)
	want("23:00", core.RouteComment, core.PriorityHistory, 10*23.0/24-total)
	want("23:00", core.RouteEmbed, core.PriorityNormal, 2*2.0/24)
	// Never over the day's cap.
	at(23*time.Hour + 59*time.Minute)
	spend(t, e, core.RouteComment, 10-total-0.01)
	for _, route := range []string{core.RouteComment, core.RoutePost, core.RouteImage, core.RouteVideo, core.RouteEmbed} {
		if got := open(t, e.p.Budget, route, core.PriorityUrgent); got > 0.0102 {
			t.Errorf("a cent left of the day, %s may spend $%.4f", route, got)
		}
	}
}

// TestSpreadDay plays a day of rounds every ten minutes against the caps:
// new items by a day's pattern, busiest in the evening, and a history that
// never ends. What is published is read within the hour or so all day long,
// history has the rest, and the day ends near its cap, never over it.
func TestSpreadDay(t *testing.T) {
	e := setup(t, spreadCaps)
	at := clock(e)
	b := e.p.Budget
	// New items a day in dollars: 80% of the comments' and posts' caps, half
	// the images', and videos that one server can't keep up with.
	routes := []struct {
		name string
		live float64
		text bool
	}{{core.RoutePost, 1.6, true}, {core.RouteComment, 2.1, true}, {core.RouteImage, 1, false}, {core.RouteVideo, 0.26, false}}
	weight := func(h int) float64 {
		return []float64{3, 2, 1, 1, 1, 2, 3, 4, 5, 6, 6, 6, 6, 6, 6, 6, 7, 7, 8, 9, 10, 10, 8, 6}[h] / 129
	}
	const step, bit = 10 * time.Minute, 0.004 // a request's cost
	waiting, longest := map[string][]time.Duration{}, map[string]time.Duration{}
	owed, history, total := map[string]float64{}, 0.0, 0.0
	for now := time.Duration(0); now < 24*time.Hour; now += step {
		at(now)
		for _, r := range routes {
			for owed[r.name] += r.live * weight(int(now.Hours())) / 6; owed[r.name] >= bit; owed[r.name] -= bit {
				waiting[r.name] = append(waiting[r.name], now)
			}
			for {
				pri := core.PriorityNormal
				if len(waiting[r.name]) == 0 {
					if pri = core.PriorityHistory; r.name == core.RouteVideo {
						break
					}
				}
				ok, err := b.AllowAt(context.Background(), r.name, bit, pri)
				if err != nil {
					t.Fatal(err)
				}
				if !ok {
					break
				}
				spend(t, e, r.name, bit)
				total += bit
				if pri == core.PriorityHistory {
					history += bit
					continue
				}
				longest[r.name] = max(longest[r.name], now-waiting[r.name][0])
				waiting[r.name] = waiting[r.name][1:]
			}
		}
		// Embeddings take all they may.
		for {
			if ok, err := b.AllowAt(context.Background(), core.RouteEmbed, bit, core.PriorityNormal); err != nil {
				t.Fatal(err)
			} else if !ok {
				break
			}
			spend(t, e, core.RouteEmbed, bit)
			total += bit
		}
	}
	t.Logf("total $%.2f, history $%.2f, longest wait %v, still waiting: %d posts, %d comments, %d images", total, history, longest,
		len(waiting[core.RoutePost]), len(waiting[core.RouteComment]), len(waiting[core.RouteImage]))
	if total > 10 || total < 9.6 {
		t.Errorf("the day spent $%.2f, want close to $10 and not more", total)
	}
	if history < 2 {
		t.Errorf("history had $%.2f, want what new items left", history)
	}
	for _, r := range routes {
		if longest[r.name] > 2*time.Hour {
			t.Errorf("%s: a new item waited %v", r.name, longest[r.name])
		}
		if n := len(waiting[r.name]); float64(n)*bit > r.live/20 {
			t.Errorf("%s: %d new requests left at midnight", r.name, n)
		}
	}
}

// TestSpreadRounds: a batch round sends the hour's part and no more, the
// next hour the next part, and what the urgent items waiting will cost isn't
// given to the batch.
func TestSpreadRounds(t *testing.T) {
	ctx := context.Background()
	e := setup(t, func(c *config.Analysis) {
		smallRounds(0.72)(c) // 0.03 an hour
		c.Budget.Spread = config.BudgetSpread{Enabled: true, LateFrom: 22 * time.Hour, UrgentShare: 0.1}
	})
	at := clock(e)
	waitingThreads(t, e, "fb", 60, 10, 30*time.Hour)
	waitingThreads(t, e, "tt", 60, 10, 3*time.Hour)
	at(time.Minute)
	by := round(t, e)
	first := by["fb"] + by["tt"]
	if first < 0.02 || first > 0.027 || by["fb"] == 0 || by["tt"] == 0 {
		t.Fatalf("the first hour spent %v, want its part of the cap on both", by)
	}
	if by = round(t, e); by["fb"]+by["tt"] != first {
		t.Fatalf("a second round in the hour spent %v after %v", by, first)
	}
	// Held items are free again when the hour opens.
	if n := e.count(t, `SELECT count(*) FROM analysis.analysis_queue WHERE lease_until IS NOT NULL AND request_id IS NULL`); n != 0 {
		t.Fatalf("%d items still claimed", n)
	}
	if _, err := e.s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET not_before = now()`); err != nil {
		t.Fatal(err)
	}
	at(time.Hour + time.Minute)
	if by = round(t, e); by["fb"]+by["tt"] < first+0.02 || by["fb"]+by["tt"] > 0.054 {
		t.Fatalf("the second hour's round brought the day to %v", by)
	}

	// Third hour: more urgent comments wait than its part pays for, so the
	// batch leaves the money to them.
	if _, err := e.s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET not_before = now()`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.DB.Exec(ctx, `WITH u AS (SELECT content_id FROM analysis.analysis_queue WHERE request_id IS NULL LIMIT 100)
		UPDATE analysis.analysis_queue q SET lane = 'realtime', priority = 0 FROM u WHERE q.content_id = u.content_id`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.DB.Exec(ctx, `INSERT INTO analysis.provider_requests (request_id, route, lane, provider, model, items, status, output_tokens, cost_usd, created_at)
		SELECT gen_random_uuid(), 'comment', l, 'p', 'm', 10, 'done', 1500, 0.005, $1::timestamptz - interval '1 minute'
		FROM generate_series(1, 100), unnest(ARRAY['batch', 'realtime']) l`, e.s.DayStart(time.Now())); err != nil {
		t.Fatal(err)
	}
	at(2*time.Hour + time.Minute)
	before := by["fb"] + by["tt"]
	if by = round(t, e); by["fb"]+by["tt"] != before {
		t.Fatalf("with 100 urgent comments waiting, the batch spent %v after %v", by, before)
	}
	if n, err := e.p.RealtimeOnce(ctx); err != nil || n == 0 {
		t.Fatalf("urgent comments sent: %d, %v", n, err)
	}
	if by, err := e.s.SpendByPlatform(ctx, core.RouteComment, e.s.DayStart(time.Now()), store.LineDay); err != nil || by["fb"]+by["tt"] <= before {
		t.Fatalf("urgent comments spent nothing: %v, %v", by, err)
	}
}

// TestRoundSize: with the caps opened hour by hour a round claims what the
// open money pays for and a quarter more, within its limits.
func TestRoundSize(t *testing.T) {
	ctx := context.Background()
	e := setup(t, spreadCaps)
	at := clock(e)
	size := func() int {
		t.Helper()
		n, err := e.p.RoundSize(ctx, core.RouteComment)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	at(time.Minute)
	if n := size(); n != e.p.Cfg.Batch.MaxItems {
		t.Fatalf("not measured yet: %d items a round", n)
	}
	// Yesterday's 100 requests: 40 comments each for $0.0026.
	if _, err := e.s.DB.Exec(ctx, `INSERT INTO analysis.provider_requests (request_id, route, lane, provider, model, items, status, output_tokens, cost_usd, created_at)
		SELECT gen_random_uuid(), 'comment', 'batch', 'p', 'm', 40, 'done', 2400, 0.0026, $1::timestamptz - interval '10 minutes' FROM generate_series(1, 100)`,
		e.s.DayStart(time.Now())); err != nil {
		t.Fatal(err)
	}
	at(11 * time.Minute) // the measures are read again
	if n, want := size(), int(1.25*0.9*2.6/24/0.000065); n < want-2 || n > want+2 {
		t.Fatalf("%d items a round, want about %d", n, want)
	}
	spend(t, e, core.RouteComment, 0.9*2.6/24)
	if n := size(); n != 200 {
		t.Fatalf("no money open: %d items a round, want the least", n)
	}
}
