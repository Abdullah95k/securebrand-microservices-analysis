package pipeline

import (
	"context"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// Budget caps spend per day (in the store's timezone), globally and per
// route. Spend comes from provider_requests (actual cost, or the expected
// cost of requests still in flight: store.SpendByRoute), refreshed every
// 30 seconds, plus what this process added since. It also keeps each
// route's measure (output per item, prefix cache hits), which the
// estimate prices requests at.
type Budget struct {
	Store        *store.Store
	DailyUSD     float64
	RouteUSD     map[string]float64
	UrgentExempt bool
	// SampleShare (analysis.comments.sample_budget_share, while the
	// comment sample is below 1): the share of the daily cap the sample
	// and history may use; the rest is kept for the comments always read
	// (owner D-093). 0 = no reserve.
	SampleShare float64
	// HistoryShare (analysis.history.budget_share): the share of its
	// route's cap up to which history is sent; the rest is kept for live
	// items. 0 or 1 = no reserve.
	HistoryShare float64
	// MediaHistoryShare (analysis.media.history_share) is the same for the
	// files of old posts and comments, on the image and video routes. 0 is no
	// money for them at all, not no reserve.
	MediaHistoryShare float64
	// Spread (analysis.budget.spread) opens the caps hour by hour.
	Spread config.BudgetSpread
	// Line (analysis.history.line) is the old text's own money, beside all
	// of the above.
	Line config.HistoryLine
	// Full (analysis.comments.full.line) is the same for the old comments of
	// the set read in full.
	Full config.HistoryLine
	// urgent is KeepForUrgent's, by route.
	urgent map[string]float64

	mu        sync.Mutex
	day       time.Time
	refreshed time.Time
	spent     float64
	route     map[string]float64
	now       func() time.Time

	// lines is what each line has paid (refreshLine).
	lines map[store.Line]*linePaid

	measuredAt time.Time
	measures   map[string]store.RouteMeasure
}

// DefaultOutPerItem is the output tokens a request is estimated at per
// item while its route has no measure (fewer than store.MinMeasuredRequests
// answered in the last day): one-comment requests answered with 148 on
// 11 Nov. Without a measure the prefix is estimated as a cache miss.
const DefaultOutPerItem = 150

// measureEvery is how often the routes' measures are read again; they
// are over the last day, so they move slowly.
const measureEvery = 10 * time.Minute

// Measure is what the estimate prices the route's requests at: its
// output tokens per item and the share of its prefix read from the cache,
// over the last day's answered requests (store.RouteMeasures, read every
// 10 minutes). Without a measure: DefaultOutPerItem, and the prefix
// missing the cache. If the measures can't be read, the last ones stand.
func (b *Budget) Measure(ctx context.Context, route string) store.RouteMeasure {
	def := store.RouteMeasure{OutPerItem: DefaultOutPerItem}
	if b == nil || b.Store == nil {
		return def
	}
	now := b.clock()
	b.mu.Lock()
	stale := b.measuredAt.IsZero() || now.Sub(b.measuredAt) >= measureEvery
	if stale {
		b.measuredAt = now // one reader at a time
	}
	b.mu.Unlock()
	if stale {
		m, err := b.Store.RouteMeasures(ctx, now.Add(-24*time.Hour))
		if err != nil {
			slog.Warn("analysis: route measures not read, the last ones stand", "err", err)
		} else {
			b.mu.Lock()
			b.measures = m
			b.mu.Unlock()
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if m, ok := b.measures[route]; ok && m.OutPerItem > 0 {
		return m
	}
	return def
}

func (b *Budget) clock() time.Time {
	if b.now != nil {
		return b.now()
	}
	return time.Now()
}

// limited reports whether any cap is configured.
func (b *Budget) limited() bool {
	if b.DailyUSD > 0 {
		return true
	}
	for _, v := range b.RouteUSD {
		if v > 0 {
			return true
		}
	}
	return false
}

// Allow reports whether a request estimated at est USD may run now.
func (b *Budget) Allow(ctx context.Context, route string, est float64, urgent bool) (bool, error) {
	pri := core.PriorityNormal
	if urgent {
		pri = core.PriorityUrgent
	}
	return b.AllowAt(ctx, route, est, pri)
}

// AllowAt is Allow for a request of items of priority pri. With the caps
// opened hour by hour (Spread), a request may use what is open to its
// priority: the comment sample and history less than live items, and live
// items less than urgent ones. Without, the priority makes no difference
// but UrgentExempt's (Reserved and HistoryWaits hold the others back).
func (b *Budget) AllowAt(ctx context.Context, route string, est float64, pri int) (bool, error) {
	if b == nil || !b.limited() {
		return true, nil
	}
	if pri == core.PriorityUrgent && b.UrgentExempt {
		return true, nil
	}
	if err := b.refresh(ctx); err != nil {
		return false, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	ok := est <= b.left(route, pri)
	switch {
	case ok:
		ametrics.BudgetPaused.Set(0)
	case est > b.leftToday(route): // the day's end, not an hour's
		ametrics.BudgetPaused.Set(1)
	}
	return ok, nil
}

// spreadRoutes are the routes whose caps open hour by hour: those that
// follow what is published. The daily jobs (keywords, curation) run at their
// own time, on their whole cap.
var spreadRoutes = map[string]bool{core.RouteComment: true, core.RoutePost: true, core.RouteImage: true, core.RouteVideo: true, core.RouteEmbed: true}

// spreads reports whether the route's cap opens hour by hour.
func (b *Budget) spreads(route string) bool {
	return b != nil && b.Spread.Enabled && spreadRoutes[route] && b.RouteUSD[route] > 0
}

// historyShare is history's share of the route's cap; 1: no reserve.
func (b *Budget) historyShare(route string) float64 {
	if route == core.RouteImage || route == core.RouteVideo {
		return b.MediaHistoryShare
	}
	if b.HistoryShare <= 0 {
		return 1
	}
	return b.HistoryShare
}

// left is the money open now to the route's requests of priority pri
// (+Inf without a cap; the caller holds mu). With Spread:
//   - live items may use what the hours begun so far opened, but for the
//     part kept for urgent ones and what the urgent ones waiting will cost;
//   - the comment sample and history only their shares of it, so the rest
//     waits for the live items still to come;
//   - from late_from on, no share is held back any more, and new posts and
//     comments go on past their own cap with what the other routes left of
//     the day so far; an hour later so do images, videos, the sample and
//     history. Embeddings don't: their queue is never empty.
func (b *Budget) left(route string, pri int) float64 {
	left := b.leftToday(route)
	if pri >= core.PriorityHistory && b.historyShare(route) <= 0 {
		return 0
	}
	if !b.spreads(route) {
		return left
	}
	limit, since := b.RouteUSD[route], b.clock().Sub(b.day)
	open := limit * min(max(math.Floor(since.Hours())+1, 1), 24) / 24
	text := route == core.RouteComment || route == core.RoutePost
	kept, waiting := 0.0, 0.0
	if text && pri != core.PriorityUrgent {
		kept, waiting = b.Spread.UrgentShare, b.urgent[route]
	}
	if since < b.Spread.LateFrom {
		share := 1 - kept
		if pri >= core.PriorityBackground && b.SampleShare > 0 {
			share = min(share, b.SampleShare)
		}
		if pri >= core.PriorityHistory {
			share = min(share, b.historyShare(route))
		}
		return min(left, open*share-waiting-b.route[route])
	}
	// Only the last hour's part of what is kept for urgent items still is.
	// The sample and history have the running hour's part by the minute, so
	// new items find the rest of it.
	byNow := min(since.Hours(), 24) / 24
	own := open - kept*limit/24 - b.route[route]
	if pri >= core.PriorityBackground {
		own = limit*byNow - b.route[route]
	}
	if b.DailyUSD > 0 && route != core.RouteEmbed && (text && pri < core.PriorityBackground || since >= b.Spread.LateFrom+time.Hour) {
		// By the minute too, for the others' new items.
		own = max(own, b.DailyUSD*byNow-b.spent)
	}
	return min(b.leftOfDay(), own-waiting)
}

// leftOfDay is what is left of the day's cap (+Inf without one).
func (b *Budget) leftOfDay() float64 {
	if b.DailyUSD <= 0 {
		return math.Inf(1)
	}
	return b.DailyUSD - b.spent
}

// leftToday is what is left of the route's cap and the day's, however much
// of it has opened.
func (b *Budget) leftToday(route string) float64 {
	left := b.leftOfDay()
	if limit := b.RouteUSD[route]; limit > 0 {
		left = min(left, limit-b.route[route])
	}
	return left
}

// KeepForUrgent holds usd of the route's open money back from everything
// but urgent items: what those waiting now will cost, so they go first when
// the next hour opens (with Spread only; until the next call).
func (b *Budget) KeepForUrgent(route string, usd float64) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.urgent == nil {
		b.urgent = map[string]float64{}
	}
	b.urgent[route] = usd
}

// Wait is how long work held by the budget waits before it is tried again:
// at most d, and with the route's cap opening hour by hour no longer than
// until the next hour opens.
func (b *Budget) Wait(route string, d time.Duration) time.Duration {
	if b == nil || !b.spreads(route) {
		return d
	}
	now := b.clock()
	since := now.Sub(b.Store.DayStart(now))
	return min(d, since.Truncate(time.Hour)+time.Hour-since+time.Second)
}

// Left is the money open now to the route's live items, for the size of a
// round (+Inf without a cap).
func (b *Budget) Left(ctx context.Context, route string) (float64, error) {
	if b == nil || !b.limited() {
		return math.Inf(1), nil
	}
	if err := b.refresh(ctx); err != nil {
		return 0, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.left(route, core.PriorityNormal), nil
}

// Exhausted reports whether the day's cap, or the route's, is already
// reached: no request of that route, urgent ones aside, can run until the
// next day (with Spread: the next hour). A caller
// with expensive preparation (the media worker fetching and decoding a
// file) asks this first, so a paused budget costs no work.
func (b *Budget) Exhausted(ctx context.Context, route string) (bool, error) {
	if b == nil || !b.limited() {
		return false, nil
	}
	if err := b.refresh(ctx); err != nil {
		return false, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	done := b.left(route, core.PriorityNormal) <= 0
	if done && b.leftToday(route) <= 0 { // the day's end, not an hour's
		ametrics.BudgetPaused.Set(1)
	}
	return done, nil
}

// Reserved reports whether today's spend has reached the share of the
// daily cap the sample may use (SampleShare), or the route's spend that
// share of the route's cap: from then on only the route's live entries
// (normal or urgent priority) are claimed, so the comments always read
// keep the rest of the day's cap.
func (b *Budget) Reserved(ctx context.Context, route string) (bool, error) {
	if b == nil || b.SampleShare <= 0 || b.SampleShare >= 1 {
		return false, nil
	}
	limit := b.RouteUSD[route]
	if b.DailyUSD <= 0 && limit <= 0 {
		return false, nil
	}
	if err := b.refresh(ctx); err != nil {
		return false, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.spreads(route) {
		return b.left(route, core.PriorityBackground) <= 0, nil
	}
	return (b.DailyUSD > 0 && b.spent >= b.SampleShare*b.DailyUSD) ||
		(limit > 0 && b.route[route] >= b.SampleShare*limit), nil
}

// HistoryWaits reports whether history (core.PriorityHistory, and old
// posts' files) waits for the rest of the day: the route's spend has
// reached HistoryShare of its cap, or of the daily cap when the route has
// none, or the sample waits too (Reserved). The caps of the routes add up
// to about the day's, so a route's own cap is what its live items need kept.
func (b *Budget) HistoryWaits(ctx context.Context, route string) (bool, error) {
	if b == nil {
		return false, nil
	}
	share := b.historyShare(route)
	if share <= 0 {
		return true, nil
	}
	if reserved, err := b.Reserved(ctx, route); err != nil || reserved {
		return reserved, err
	}
	limit := b.RouteUSD[route]
	if share >= 1 || b.DailyUSD <= 0 && limit <= 0 {
		return false, nil
	}
	if err := b.refresh(ctx); err != nil {
		return false, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.spreads(route) {
		return b.left(route, core.PriorityHistory) <= 0, nil
	}
	if limit > 0 {
		return b.route[route] >= share*limit, nil
	}
	return b.spent >= share*b.DailyUSD, nil
}

// Add records spend this process just committed to (until the next
// refresh reads it back from the database).
func (b *Budget) Add(route string, usd float64) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.spent += usd
	if b.route == nil {
		b.route = map[string]float64{}
	}
	b.route[route] += usd
	ametrics.SpentToday.Set(b.spent)
	b.mu.Unlock()
}

func (b *Budget) refresh(ctx context.Context) error {
	now := b.clock()
	start := b.Store.DayStart(now)
	b.mu.Lock()
	fresh := start.Equal(b.day) && now.Sub(b.refreshed) < 30*time.Second
	b.mu.Unlock()
	if fresh {
		return nil
	}
	spend, err := b.Store.SpendByRoute(ctx, start)
	if err != nil {
		return err
	}
	var total float64
	routes := map[string]float64{}
	for _, r := range spend {
		total += r.Counted
		routes[r.Route] = r.Counted
	}
	b.mu.Lock()
	b.day, b.refreshed, b.spent, b.route = start, now, total, routes
	b.mu.Unlock()
	ametrics.SpentToday.Set(total)
	ametrics.BudgetUSD.Set(b.DailyUSD)
	return nil
}

// lineEnd is how little of the line's total counts as spent: less than a
// request may cost, so old text never waits for money that pays for none.
const lineEnd = 0.05

// LineState says in words that the line for old text with left of its total is
// done ("" while it pays).
func LineState(left float64) string {
	if left >= lineEnd {
		return ""
	}
	return ": all of it is spent, so old text is paid from the day's budget again, within history.budget_share"
}

// linePaid is what a line has paid since day began, and in all.
type linePaid struct {
	day, refreshed time.Time
	today, total   float64
}

// line is a line's money, what it has paid, and its gauges (the caller holds
// mu).
func (b *Budget) line(l store.Line) (money config.HistoryLine, paid *linePaid, today, left prometheus.Gauge) {
	if b.lines == nil {
		b.lines = map[store.Line]*linePaid{}
	}
	if paid = b.lines[l]; paid == nil {
		paid = &linePaid{}
		b.lines[l] = paid
	}
	if l == store.LineFull {
		return b.Full, paid, ametrics.FullLineToday, ametrics.FullLineLeft
	}
	return b.Line, paid, ametrics.OldLineToday, ametrics.OldLineLeft
}

// LinePays reports whether a line pays now: it is on and its total isn't
// spent. What it pays for then waits for it, also once its amount for today
// is spent.
func (b *Budget) LinePays(ctx context.Context, l store.Line) (bool, error) {
	if b == nil {
		return false, nil
	}
	b.mu.Lock()
	money, _, _, _ := b.line(l)
	b.mu.Unlock()
	if !money.On() {
		return false, nil
	}
	if err := b.refreshLine(ctx, l); err != nil {
		return false, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	money, paid, _, _ := b.line(l)
	return money.TotalUSD-paid.total >= lineEnd, nil
}

// LineLeft is what a line may pay now: what is left of its amount for today,
// opened hour by hour with Spread as the caps are, so what it pays for never
// fills the batches at once, and of its total. 0 when it doesn't pay.
func (b *Budget) LineLeft(ctx context.Context, l store.Line) (float64, error) {
	if pays, err := b.LinePays(ctx, l); err != nil || !pays {
		return 0, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	money, paid, _, _ := b.line(l)
	open := money.DailyUSD
	if b.Spread.Enabled {
		open *= min(max(math.Floor(b.clock().Sub(paid.day).Hours())+1, 1), 24) / 24
	}
	return max(min(open-paid.today, money.TotalUSD-paid.total), 0), nil
}

// AddLine is Add for a line.
func (b *Budget) AddLine(l store.Line, usd float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, paid, _, _ := b.line(l)
	paid.today += usd
	paid.total += usd
	b.lineMetrics(l)
}

// lineMetrics sets a line's gauges (the caller holds mu).
func (b *Budget) lineMetrics(l store.Line) {
	money, paid, today, left := b.line(l)
	today.Set(paid.today)
	left.Set(max(money.TotalUSD-paid.total, 0))
}

func (b *Budget) refreshLine(ctx context.Context, l store.Line) error {
	now := b.clock()
	start := b.Store.DayStart(now)
	b.mu.Lock()
	_, paid, _, _ := b.line(l)
	fresh := start.Equal(paid.day) && now.Sub(paid.refreshed) < 30*time.Second
	b.mu.Unlock()
	if fresh {
		return nil
	}
	today, total, err := b.Store.LineSpend(ctx, l, start)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	*paid = linePaid{day: start, refreshed: now, today: today, total: total}
	b.lineMetrics(l)
	return nil
}
