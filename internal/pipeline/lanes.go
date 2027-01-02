package pipeline

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/run"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/registry"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// RunRealtime runs the real-time lane until ctx ends: each worker claims a
// route's due items, groups them by thread and analyses the groups. While
// the lane is empty one worker polls, every realtime.poll at first and
// then less often, up to realtime.idle_poll (run.Idle): the database is
// shared, and an idle poll every second per worker kept its connections
// busy.
func (p *Pipeline) RunRealtime(ctx context.Context) error {
	workers := max(p.Cfg.Realtime.Workers, 1)
	idle := &run.Idle{Min: p.Cfg.Realtime.Poll, Max: p.Cfg.Realtime.IdlePoll}
	if idle.Min <= 0 {
		idle.Min = time.Second
	}
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				n, err := p.RealtimeOnce(ctx)
				if err != nil && ctx.Err() == nil {
					slog.Warn("analysis: realtime lane", "err", err)
				}
				if n > 0 {
					idle.Busy()
					continue
				}
				idle.Wait(ctx)
			}
		}()
	}
	wg.Wait()
	return nil
}

// RealtimeOnce claims and analyses one round of real-time items, all
// routes; it returns the items processed.
func (p *Pipeline) RealtimeOnce(ctx context.Context) (int, error) {
	total := 0
	// A failing route must not hold the others back: every route gets its
	// round, errors are reported together.
	var errs []error
	for _, route := range routeOrder {
		rc, ok := p.Cfg.Routes[route]
		if !ok || !rc.On() || p.Providers.NoCredit(rc.Provider) {
			continue
		}
		cctx, lease := ctx, p.Cfg.Realtime.Lease
		if p.own(rc.Provider) {
			// Without a fallback, what waits for our own server stays where it
			// is while that is down.
			if !p.Providers.Available(rc.Provider) && !p.Providers.Has(rc.FallbackProvider) {
				continue
			}
			lease = max(lease, p.submitLease()) // it takes longer over a request
		} else {
			var err error
			if cctx, err = p.withinShares(ctx, route); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		claimed, err := p.Store.Claim(cctx, core.LaneRealtime, route, p.Cfg.Grouping.MaxItems*2, lease, p.Cfg.Realtime.Wait)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		total += len(claimed)
		atOnce := p.atOnce(rc.Provider)
		if p.Providers.Trying(rc.Provider) {
			atOnce = 1 // it takes no more until it is known to be back
		}
		if err := p.runGroups(ctx, p.Groups(ctx, route, claimed), core.LaneRealtime, atOnce); err != nil {
			errs = append(errs, err)
		}
	}
	return total, errors.Join(errs...)
}

// runGroups analyses the groups, atOnce of them side by side.
func (p *Pipeline) runGroups(ctx context.Context, groups []group, lane string, atOnce int) error {
	errs := make([]error, len(groups))
	if atOnce <= 1 {
		for i, g := range groups {
			errs[i] = p.RunGroup(ctx, g, lane)
		}
		return errors.Join(errs...)
	}
	places := make(chan struct{}, atOnce)
	var wg sync.WaitGroup
	for i, g := range groups {
		places <- struct{}{}
		wg.Go(func() {
			defer func() { <-places }()
			if ctx.Err() != nil { // stopping: back at once, not when the lease ends
				errs[i] = p.Store.ReleaseUnsent(context.WithoutCancel(ctx), ids(g.items), g.route, 0)
				return
			}
			errs[i] = p.RunGroup(ctx, g, lane)
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// withinShares narrows a claim of the route to what today's spend leaves
// room for: past the sample's share of the cap only live entries (the
// comment sample and history wait; owner D-093), past history's share
// everything but history.
func (p *Pipeline) withinShares(ctx context.Context, route string) (context.Context, error) {
	if reserved, err := p.Budget.Reserved(ctx, route); err != nil {
		return ctx, err
	} else if reserved {
		return store.LiveOnly(ctx), nil
	}
	if waits, err := p.Budget.HistoryWaits(ctx, route); err != nil {
		return ctx, err
	} else if waits {
		return store.NoHistory(ctx), nil
	}
	return ctx, nil
}

// RunBatch submits batch-lane items at start and then every
// batch.submit_every, and collects finished batches at start and then every
// batch.poll_every, in two loops of their own, until ctx ends. Collecting a
// batch can take minutes (its results are written a request at a time):
// with both in one loop, a poll collecting several batches held back every
// submission, and on 11 Nov no batch was sent for over an hour.
func (p *Pipeline) RunBatch(ctx context.Context) error {
	var wg sync.WaitGroup
	loop := func(name string, every time.Duration, fn func(context.Context) error) {
		defer wg.Done()
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			// The first run is at start, not one interval later: a restart
			// then delays the queue by a round's build time only.
			if err := fn(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("analysis: "+name, "err", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}
	wg.Go(func() { p.RunDirect(ctx) })
	wg.Add(3)
	go loop("posts to their route", time.Hour, p.PostsToTheirRoute)
	if p.Cfg.MediaContext.Posts {
		wg.Add(2)
		go loop("posts waiting for their files", time.Minute, p.EndMediaWaits)
		go loop("posts whose files came late", 5*time.Minute, p.ReadForMedia)
	}
	go loop("batch submit", p.Cfg.Batch.SubmitEvery, p.SubmitBatches)
	go loop("batch poll", p.Cfg.Batch.PollEvery, p.PollBatches)
	wg.Wait()
	return nil
}

// movePosts is how many posts one step of PostsToTheirRoute takes.
const movePosts = 2000

// PostsToTheirRoute brings the posts waiting on the comments' route that are
// longer than grouping.post_short_chars to the posts' route, step by step
// until none is left.
func (p *Pipeline) PostsToTheirRoute(ctx context.Context) error {
	if rc, ok := p.Cfg.Routes[core.RoutePost]; !ok || !rc.On() {
		return nil
	}
	var moved, done int
	for {
		m, d, err := p.Store.PostsToTheirRoute(ctx, p.Cfg.Grouping.PostShortChars, movePosts)
		moved, done = moved+m, done+d
		if err != nil || m+d < movePosts {
			if moved+done > 0 {
				slog.Info("analysis: posts brought to the posts' route", "moved", moved, "read_already", done)
			}
			return err
		}
	}
}

// SubmitBatches claims batch-lane items per route and sends them through
// the provider's batch API; a provider without one gets them in real time.
// First, work an earlier round claimed but never sent (the process stopped
// or failed in between) is given back.
func (p *Pipeline) SubmitBatches(ctx context.Context) error {
	if reqs, items, err := p.Store.ReleaseStrandedBatch(ctx, p.submitLease()); err != nil {
		slog.Warn("analysis: releasing stranded batch work", "err", err)
	} else if reqs > 0 || items > 0 {
		slog.Warn("analysis: released batch work that was claimed but never sent", "requests", reqs, "items", items)
	}
	// Collection behind (12 Nov: one batch collected every 22 minutes while
	// a round sent up to three every ten): no new batch until it catches
	// up, so answers aren't paid for faster than they are taken in.
	if limit := p.Cfg.Batch.MaxOpen; limit > 0 {
		if n, err := p.Store.OpenBatchCount(ctx); err != nil {
			return err
		} else if n > int64(limit) {
			slog.Warn("analysis: batch round skipped: too many batches open, collection behind", "open", n, "max_open", limit)
			return nil
		}
	}
	var errs []error
	for _, route := range routeOrder {
		rc, ok := p.Cfg.Routes[route]
		if !ok || !rc.On() || p.Providers.NoCredit(rc.Provider) || p.direct(route) { // RunDirect's
			continue
		}
		if err := p.submitRoute(ctx, route, rc.Provider, rc.Model); err != nil {
			errs = append(errs, err)
		}
	}
	// After every route's own round: new items never wait for old ones.
	if err := p.submitFullLine(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := p.submitOldLine(ctx); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// oldLineRoutes are the routes whose old items the line for old text pays,
// in the order they take turns within a step: long posts, then short posts
// and comments.
var oldLineRoutes = []string{core.RoutePost, core.RouteComment}

// submitOldLine sends old posts and comments paid from their own line
// (analysis.history.line), as far as it is open now: step by step in the
// order of history.newest_first across both routes, so no old comment of a
// step goes before the posts of the steps before it. In a step the routes
// share the money, and what one leaves goes to the other.
func (p *Pipeline) submitOldLine(ctx context.Context) error {
	var routes []string
	for _, route := range oldLineRoutes {
		if rc, ok := p.Cfg.Routes[route]; ok && rc.On() {
			routes = append(routes, route)
		}
	}
	for step := 1; step <= store.OldSteps; step++ {
		for again := true; again; {
			again = false
			for i, route := range routes {
				left, err := p.Budget.LineLeft(ctx, store.LineOld)
				if err != nil || left <= 0 {
					return err
				}
				claimed, more, err := p.lineRound(ctx, store.LineOld, route, left/float64(len(routes)-i),
					func(limit int) (context.Context, []store.Claimed, error) {
						return p.Store.ClaimOldStep(ctx, route, step, limit, p.submitLease())
					})
				if err != nil || !more {
					return err
				}
				again = again || claimed > 0
			}
		}
	}
	return nil
}

// submitFullLine sends the old posts and comments of the set read in full
// (analysis.comments.full), the newest first, as far as their own money is open
// now. The posts go first: they are few.
func (p *Pipeline) submitFullLine(ctx context.Context) error {
	for _, route := range []string{core.RoutePost, core.RouteComment} {
		if rc, ok := p.Cfg.Routes[route]; !ok || !rc.On() {
			continue
		}
		for {
			left, err := p.Budget.LineLeft(ctx, store.LineFull)
			if err != nil || left <= 0 {
				return err
			}
			claimed, more, err := p.lineRound(ctx, store.LineFull, route, left, func(limit int) (context.Context, []store.Claimed, error) {
				return p.Store.ClaimFull(ctx, route, limit, p.submitLease())
			})
			if err != nil || !more {
				return err
			}
			if claimed == 0 {
				break
			}
		}
	}
	return nil
}

// lineRound sends one round of a route's items that line pays, as claim gives
// them, for about usd. more is false once the line has no money left for a
// request, or the provider takes none now.
func (p *Pipeline) lineRound(ctx context.Context, line store.Line, route string, usd float64,
	claim func(limit int) (context.Context, []store.Claimed, error)) (claimed int, more bool, err error) {
	rc := p.Cfg.Routes[route]
	if _, ok := p.Providers.Batcher(rc.Provider); !ok || !p.Providers.Available(rc.Provider) {
		return 0, false, nil // batch prices only; it waits
	}
	if p.batchesPaused(route) {
		return 0, true, nil // the other route's old items go on
	}
	size := p.itemsFor(ctx, route, usd)
	ctx, cs, err := claim(min(size, p.Cfg.Batch.MaxItems))
	if err != nil || len(cs) == 0 {
		return 0, true, err
	}
	held, err := p.sendRound(ctx, route, rc.Provider, rc.Model, cs, size, line)
	return len(cs), !held, err
}

// topUp adds to a round's claim each claimed thread's other waiting
// comments, and each claimed page's other waiting short posts (posts on
// the comment route, grouped by page), up to grouping.max_items a thread
// or page and limit in all, threads first: a claim of the
// oldest items holds one or two items of most threads and pages, and
// Groups packs only what was claimed. Items retried after a fault of their
// own answer (sent alone) don't take part, nor does the post route (long
// posts pack together whatever their page). The platforms' threads and pages
// take turns (byTurns), so the limit doesn't go to one platform. With
// history.newest_first, old comments join only once the round has come to
// their place in line (store.ClaimThreads), and with comments.sample_first so
// do the top comments with few likes (store.OnlyNeeded).
func (p *Pipeline) topUp(ctx context.Context, route string, claimed []store.Claimed, limit int, lease time.Duration) ([]store.Claimed, error) {
	per := p.Cfg.Grouping.MaxItems
	if limit <= 0 || per <= 1 || route == core.RoutePost {
		return claimed, nil
	}
	var threads, pages keyRoom
	old := 0 // how far the round has come in the order of old items
	behind := p.Store.SampleFirst > 0
	for _, c := range claimed {
		old = max(old, c.Old)
		if c.Priority >= core.PriorityBackground && !c.Sample {
			behind = false // the round has come to those that wait behind
		}
		switch {
		case soloRetry(c):
		case c.Item.Kind == core.KindPost:
			pages.add(c.Item.SourceID)
		default:
			threads.add(c.Item.ThreadID)
		}
	}
	if behind {
		ctx = store.OnlyNeeded(ctx)
	}
	tk, tr := threads.room(per)
	more, err := p.Store.ClaimThreads(ctx, core.LaneBatch, route, tk, tr, limit, lease, old)
	if err != nil {
		return claimed, err
	}
	pk, pr := pages.room(per)
	posts, err := p.Store.ClaimPages(ctx, core.LaneBatch, route, pk, pr, limit-len(more), lease, old)
	claimed = append(append(claimed, more...), posts...)
	if err != nil {
		return claimed, err
	}
	if n := len(more) + len(posts); n > 0 {
		ametrics.ToppedUp.WithLabelValues(route).Add(float64(n))
		slog.Info("analysis: batch round topped up its threads and pages", "route", route, "claimed", len(claimed)-n,
			"added", n, "threads", len(tk), "comments_added", len(more), "pages", len(pk), "posts_added", len(posts))
	}
	return claimed, nil
}

// keyRoom counts claimed items by thread or page, in the order first seen.
type keyRoom struct {
	order []string
	have  map[string]int
}

func (k *keyRoom) add(key string) {
	if key == "" {
		return
	}
	if k.have == nil {
		k.have = map[string]int{}
	}
	if k.have[key] == 0 {
		k.order = append(k.order, key)
	}
	k.have[key]++
}

// room is each key with room left under per, and how much, the platforms
// taking turns.
func (k *keyRoom) room(per int) ([]string, []int) {
	var keys []string
	var room []int
	for _, key := range byTurns(k.order) {
		if n := per - k.have[key]; n > 0 {
			keys, room = append(keys, key), append(room, n)
		}
	}
	return keys, room
}

// claimedItems are the claimed entries' items.
func claimedItems(cs []store.Claimed) []core.Item {
	out := make([]core.Item, len(cs))
	for i, c := range cs {
		out[i] = c.Item
	}
	return out
}

// submitLease is how long claimed batch items stay leased until their
// batch is sent (batch.submit_lease); SetBatchID then leases them for the
// batch's lifetime (batch.lease).
func (p *Pipeline) submitLease() time.Duration {
	if d := p.Cfg.Batch.SubmitLease; d > 0 {
		return d
	}
	return 15 * time.Minute
}

// keepForUrgent keeps back what the route's waiting urgent items will cost,
// so a batch round takes nothing from them when the next hour opens. They
// are sent in real time, at twice a batch's price until it is measured.
func (p *Pipeline) keepForUrgent(ctx context.Context, route string) error {
	if !p.Budget.spreads(route) {
		return nil
	}
	n, err := p.Store.UrgentWaiting(ctx, route, p.Cfg.Batch.MaxItems)
	if err != nil {
		return err
	}
	m := p.Budget.Measure(ctx, route)
	per := m.RealtimeUSD
	if per == 0 {
		per = 2 * m.BatchUSD
	}
	p.Budget.KeepForUrgent(route, float64(n)*per)
	return nil
}

// minRound is the fewest items a round claims, whatever money is open.
const minRound = 200

// roundSize is how many items a round of the route claims at most, and how
// many more it tops them up with. With the caps opened hour by hour it is
// what the open money pays for at the measured cost of an item, and a
// quarter more: claiming 20,000 to send 1,500 and give the rest back, six
// times an hour, would be work for nothing.
func (p *Pipeline) roundSize(ctx context.Context, route string) (int, error) {
	if !p.Budget.spreads(route) {
		return p.itemsFor(ctx, route, math.Inf(1)), nil
	}
	left, err := p.Budget.Left(ctx, route)
	if err != nil {
		return 0, err
	}
	return p.itemsFor(ctx, route, left), nil
}

// itemsFor is how many items a round claims for usd: what it pays for at the
// route's measured cost of an item and a quarter more, at least minRound and
// at most the round's limits.
func (p *Pipeline) itemsFor(ctx context.Context, route string, usd float64) int {
	most := max(p.Cfg.Batch.MaxItems, p.Cfg.Batch.TopUpItems)
	per := p.Budget.Measure(ctx, route).BatchUSD
	if per <= 0 {
		return most
	}
	return int(min(max(1.25*usd/per, minRound), float64(most)))
}

func (p *Pipeline) submitRoute(ctx context.Context, route, prov, model string) error {
	if err := p.keepForUrgent(ctx, route); err != nil {
		return err
	}
	if p.batchesPaused(route) {
		slog.Warn("analysis: batch round skipped: the route's last batch came back without an answer", "route", route)
		return nil
	}
	// A route whose day (or the day's total) is already spent claims
	// nothing: building and releasing a round's requests would cost the
	// database for no request.
	if spent, err := p.Budget.Exhausted(ctx, route); err != nil {
		return err
	} else if spent {
		slog.Info("analysis: batch round skipped: the budget is spent for today, or for this hour", "route", route)
		return nil
	}
	if route == core.RouteComment && p.Cfg.Batch.CommentsWait > 0 {
		if _, err := p.Store.FullThreads(ctx, route, p.Cfg.Grouping.MaxItems); err != nil {
			return err
		}
	}
	if route == core.RouteComment {
		if n, err := p.Store.SetLowTopsBack(ctx, route); err != nil {
			return err
		} else if n > 0 {
			slog.Info("analysis: top comments with few likes put behind the others", "route", route, "comments", n)
		}
	}
	ctx, claimed, size, err := p.claimRound(ctx, route, 0, p.submitLease())
	if err != nil {
		return err
	}
	if len(claimed) == 0 {
		slog.Info("analysis: batch round: nothing to claim", "route", route)
		return nil
	}
	_, err = p.sendRound(ctx, route, prov, model, claimed, size, store.LineDay)
	return err
}

// sendRound tops up a round's claim to about size items and sends it. A line of
// its own (analysis.history.line, comments.full.line) pays at batch prices only:
// its items never fall back to real time. held reports that the money ended before the
// round, or that the provider took none of it.
func (p *Pipeline) sendRound(ctx context.Context, route, prov, model string, claimed []store.Claimed, size int, line store.Line) (held bool, err error) {
	batcher, hasBatch := p.Providers.Batcher(prov)
	// One line a round says what it did, so a round that sends nothing is
	// seen.
	start, first := p.now(), len(claimed)
	var sentRequests, batches int
	defer func() {
		slog.Info("analysis: batch round", "route", route, "claimed", first, "items", len(claimed),
			"requests_sent", sentRequests, "batches", batches, "line", cmp.Or(string(line), "day"), "seconds", int(p.now().Sub(start).Seconds()))
	}()
	if claimed, err = p.topUp(ctx, route, claimed, min(size, p.Cfg.Batch.TopUpItems), p.submitLease()); err != nil {
		// What was claimed goes back now rather than waiting for its lease.
		return false, errors.Join(err, p.Store.ReleaseUnsent(context.WithoutCancel(ctx), ids(claimedItems(claimed)), route, 0))
	}
	groups := p.Groups(ctx, route, claimed)
	realtime := func() error {
		var errs []error
		for _, g := range groups {
			if err := p.RunGroup(ctx, g, core.LaneBatch); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}
	if !hasBatch {
		// No batch API configured: analyse in real time.
		return false, realtime()
	}
	// While the primary's batch API keeps failing, submissions are still
	// retried (each round) unless its circuit is open. Mixing models in bulk
	// data hurts comparability, so only after batch.fallback_after does the
	// backlog go to the route's fallback in real time.
	since, down := p.downSince(prov)
	useFallback := down && p.now().Sub(since) >= p.Cfg.Batch.FallbackAfter && line == store.LineDay && p.Cfg.Routes[route].FallbackProvider != ""
	if !p.Providers.Available(prov) {
		if useFallback {
			slog.Warn("analysis: batch provider down; using the fallback", "route", route, "provider", prov, "since", since)
			return false, realtime()
		}
		p.markDown(prov)
		slog.Warn("analysis: batch provider unavailable (circuit open); the round's items wait 5 minutes",
			"route", route, "provider", prov, "items", len(claimed))
		return true, p.Store.ReleaseUnsent(ctx, ids(flatten(groups)), route, 5*time.Minute)
	}

	type pending struct {
		row store.RequestRow
		req provider.Request
		g   group
	}
	// reqs are the requests built and started but not yet sent. Each batch
	// goes out as soon as batch.max_requests of them are built, so a
	// round's first batch leaves within a minute or two, not after the
	// whole round is built, and a stopped round loses at most one batch's
	// work.
	var reqs []pending
	perBatch := max(p.Cfg.Batch.MaxRequests, 1)
	// handled are the claimed items already started as a request (sent or
	// not) or released (over budget).
	handled := map[string]bool{}
	// releaseRest gives back the claimed items not yet started as a
	// request, so none waits for its lease to run out.
	releaseRest := func() error {
		var rest []string
		for _, c := range claimed {
			if !handled[c.Item.ContentID] {
				rest = append(rest, c.Item.ContentID)
			}
		}
		if len(rest) == 0 {
			return nil
		}
		return p.Store.ReleaseUnsent(context.WithoutCancel(ctx), rest, route, 5*time.Minute)
	}
	// giveBack, on an error before the requests built were sent, closes
	// them and releases the rest, so no estimate keeps counting against
	// the budget. Batches already sent are followed as usual.
	giveBack := func(cause error) error {
		errs := []error{cause}
		if len(reqs) > 0 {
			started := make([]uuid.UUID, len(reqs))
			for i, r := range reqs {
				started[i] = r.row.ID
			}
			errs = append(errs, p.Store.AbortRequests(context.WithoutCancel(ctx), started, "batch round failed: "+cause.Error(), 5*time.Minute))
		}
		errs = append(errs, releaseRest())
		return errors.Join(errs...)
	}
	// send submits the requests built so far as one batch. done reports
	// that the round is over: the batch couldn't be sent (its requests are
	// closed; with the fallback in use, they and the groups not yet built,
	// later, go to it in real time) or can't be followed.
	send := func(later []group) (done bool, err error) {
		if len(reqs) == 0 {
			return false, nil
		}
		chunk := reqs
		reqs = nil
		batch := make([]provider.Request, len(chunk))
		reqIDs := make([]uuid.UUID, len(chunk))
		for i, r := range chunk {
			batch[i], reqIDs[i] = r.req, r.row.ID
		}
		id, err := batcher.SubmitBatch(ctx, batch)
		p.Providers.Observe(prov, err)
		if err != nil && provider.Retryable(err) {
			p.markDown(prov)
		}
		if err != nil {
			ametrics.Requests.WithLabelValues(prov, model, core.LaneBatch, "submit_error").Add(float64(len(chunk)))
			if aerr := p.Store.AbortRequests(context.WithoutCancel(ctx), reqIDs, "batch submit: "+err.Error(), 5*time.Minute); aerr != nil {
				return true, errors.Join(err, aerr)
			}
			if !useFallback {
				return true, errors.Join(err, releaseRest())
			}
			// Down for longer than batch.fallback_after: this batch and the
			// groups not yet built go to the fallback in real time (the
			// aborted items stay unclaimable for 5 minutes meanwhile).
			slog.Warn("analysis: batch provider down; using the fallback", "route", route, "provider", prov, "since", since, "err", err)
			var errs []error
			for _, r := range chunk {
				if rerr := p.RunGroup(ctx, r.g, core.LaneBatch); rerr != nil {
					errs = append(errs, rerr)
				}
			}
			for _, g := range later {
				if rerr := p.RunGroup(ctx, g, core.LaneBatch); rerr != nil {
					errs = append(errs, rerr)
				}
			}
			return true, errors.Join(errs...)
		}
		p.markUp(prov)
		if err := p.Store.SetBatchID(ctx, id, prov, model, route, reqIDs, p.Cfg.Batch.Lease); err != nil {
			// This batch was sent but can't be followed: ReleaseStrandedBatch
			// closes its requests after batch.submit_lease, and its items are
			// sent again. The groups not yet built are released now.
			return true, errors.Join(err, releaseRest())
		}
		ametrics.Requests.WithLabelValues(prov, model, core.LaneBatch, "submitted").Add(float64(len(chunk)))
		sentRequests, batches = sentRequests+len(chunk), batches+1
		slog.Info("analysis: batch submitted", "route", route, "model", model, "batch", id, "requests", len(chunk))
		return false, nil
	}
	// The platforms take turns by what each has had of the route's money
	// today, so wherever the day's money ends, it was shared equally.
	spent, err := p.Store.SpendByPlatform(ctx, route, p.Store.DayStart(p.now()), line)
	if err != nil {
		return false, giveBack(err)
	}
	sampleUSD := 0.0
	if p.Store.SampleFirst > 0 && line == store.LineDay {
		open, err := p.Budget.Left(ctx, route)
		if err != nil {
			return false, giveBack(err)
		}
		sampleUSD = open * p.Store.SampleFirst
	}
	queue := newTurns(groups, spent, p.Cfg.Batch.PostsFirst && route == core.RouteComment, sampleUSD)
	for {
		g, ok := queue.next()
		if !ok {
			break
		}
		b, err := p.build(ctx, g, model)
		if err != nil {
			return false, giveBack(err)
		}
		id := uuid.New()
		b.req.ID = id.String()
		est, worst := p.estimate(ctx, route, b, true)
		var allowed bool
		if line != store.LineDay {
			var left float64
			left, err = p.Budget.LineLeft(ctx, line)
			allowed = est <= left
		} else {
			allowed, err = p.Budget.AllowAt(ctx, route, est, g.priority)
		}
		if err != nil {
			return false, giveBack(err)
		}
		if !allowed {
			// Over the route's or the day's cap: this group and the ones
			// not built yet wait, in one release rather than a build and a
			// release per group.
			rest := ids(g.items)
			for _, r := range queue.rest() {
				rest = append(rest, ids(r.items)...)
			}
			if err := p.Store.ReleaseUnsent(ctx, rest, route, p.Budget.Wait(route, 10*time.Minute)); err != nil {
				return false, giveBack(err)
			}
			for _, cid := range rest {
				handled[cid] = true
			}
			ametrics.BudgetHeld.WithLabelValues(route).Add(float64(len(rest)))
			slog.Info("analysis: batch round held by the budget", "route", route, "requests_built", len(reqs), "items_held", len(rest), "line", cmp.Or(string(line), "day"))
			held = true
			break
		}
		if line != store.LineDay {
			p.Budget.AddLine(line, est)
		} else {
			p.Budget.Add(route, est)
		}
		queue.paid(g, est)
		row := store.RequestRow{ID: id, Route: route, Lane: core.LaneBatch, Provider: prov, Model: model,
			ContentIDs: ids(b.items), InputHashes: b.hashes, MediaSeen: b.seen, EstCostUSD: est, EstMaxUSD: worst, Line: line}
		if err := p.Store.StartRequest(ctx, row); err != nil {
			return false, giveBack(err)
		}
		for _, cid := range row.ContentIDs {
			handled[cid] = true
		}
		reqs = append(reqs, pending{row: row, req: b.req, g: g})
		if len(reqs) >= perBatch {
			if done, err := send(queue.rest()); done || err != nil {
				return true, err
			}
		}
	}
	_, err = send(nil)
	return held, err
}

// pollMax is the most open batches one poll checks.
const pollMax = 10

// collectLease is how long a batch stays claimed for its collection: a
// thousand results took about 6 minutes in production on 11 Nov.
// collectTimeout ends a collection that runs longer (a stuck download),
// before its lease runs out.
const (
	collectLease   = 30 * time.Minute
	collectTimeout = 25 * time.Minute
)

// failedHold is how long a batch whose collection failed is left out of
// polls before it is tried again.
const failedHold = 10 * time.Minute

// BatchKind is how the batches of one kind are collected: the text lanes'
// here, the media worker's of pictures.
type BatchKind struct {
	// Claim leases open batches of the kind to look at, those checked
	// longest ago first.
	Claim func(ctx context.Context, limit int, lease time.Duration) ([]store.OpenBatch, error)
	// Result stores one result. One handled already does nothing.
	Result func(ctx context.Context, r provider.BatchResult) error
	// Missing closes a request the finished batch gave no result for.
	Missing func(ctx context.Context, request uuid.UUID) error
	// Collected, when set, runs after each batch collected.
	Collected func()
	// Unanswered, when set, takes a batch whose requests all failed for one
	// reason (at least unansweredMin of them), in place of Result.
	Unanswered func(ctx context.Context, b store.OpenBatch, results []provider.BatchResult, reason string) error
	// WaitForAPI: a batch whose provider has no batch API configured now
	// waits until it has one again, rather than being closed as failed.
	WaitForAPI bool
}

// PollBatches collects the finished batches of the text lanes.
func (p *Pipeline) PollBatches(ctx context.Context) error {
	ametrics.BatchLastPoll.SetToCurrentTime()
	if n, err := p.Store.OpenBatchCount(ctx); err == nil {
		ametrics.OpenBatches.Set(float64(n))
	}
	return p.CollectBatches(ctx, BatchKind{Claim: p.Store.ClaimOpenBatches, Result: p.collectOne, Unanswered: p.unanswered,
		Missing: func(ctx context.Context, id uuid.UUID) error {
			return p.Store.FailRequest(ctx, id, "no result in batch", p.Cfg.Limits.MaxAttempts)
		},
		Collected: ametrics.BatchLastCollect.SetToCurrentTime})
}

// CollectBatches checks up to pollMax open batches, those checked longest ago
// first (ClaimOpenBatches), and collects the finished ones. Each is claimed
// as it is checked, so the lease covers its own collection; the ones not
// finished go back when the poll ends, behind the others, so the next poll
// checks the next ones: when they were given back as they were, every poll
// checked the same ten oldest, and on 12 Nov, with those still running at
// the provider, about twenty newer batches that had ended waited for hours.
// One whose collection fails is held back for failedHold, so the others
// are collected meanwhile.
func (p *Pipeline) CollectBatches(ctx context.Context, kind BatchKind) error {
	var errs []error
	var waiting []string
	for range pollMax {
		open, err := kind.Claim(ctx, 1, collectLease)
		if err != nil {
			errs = append(errs, err)
			break
		}
		if len(open) == 0 {
			break
		}
		b := open[0]
		cctx, cancel := context.WithTimeout(ctx, collectTimeout)
		done, err := p.collect(cctx, kind, b)
		cancel()
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("batch %s (%s): %w", b.ID, b.Route, err))
			if herr := p.Store.HoldBatch(context.WithoutCancel(ctx), b.ID, failedHold); herr != nil {
				errs = append(errs, herr)
			}
		case !done:
			waiting = append(waiting, b.ID)
		case kind.Collected != nil:
			kind.Collected()
		}
	}
	for _, id := range waiting {
		if err := p.Store.BatchChecked(context.WithoutCancel(ctx), id); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// resultTimeout bounds the storing of one batch result. One that takes
// longer (a lock held elsewhere, say) is left for the batch's next try and
// the batch's other results are stored meanwhile: on 12 Nov one collection
// waited half an hour before storing its first result, holding back the
// other 999 and every batch after it.
var resultTimeout = 2 * time.Minute

// progressEvery is how many results a collection stores between progress
// lines.
const progressEvery = 250

// collect collects a batch if it has finished, and reports whether it had.
// A result that can't be stored is left for the next try (its request
// stays submitted; one stored already is skipped then), the others are
// stored, and the batch ends only once every result is stored.
func (p *Pipeline) collect(ctx context.Context, kind BatchKind, b store.OpenBatch) (bool, error) {
	batcher, ok := p.Providers.Batcher(b.Provider)
	if !ok && kind.WaitForAPI {
		return false, fmt.Errorf("provider %s has no batch API configured", b.Provider)
	}
	if !ok {
		return true, p.Store.EndBatch(ctx, b.ID, "failed", "provider "+b.Provider+" has no batch API configured")
	}
	done, err := batcher.BatchDone(ctx, b.ID)
	if err != nil {
		return false, fmt.Errorf("status: %w", err)
	}
	if !done {
		return false, nil
	}
	start := p.now()
	results, err := batcher.BatchResults(ctx, b.ID)
	if err != nil {
		return true, fmt.Errorf("results download: %w", err)
	}
	slog.Info("analysis: batch collecting", "batch", b.ID, "route", b.Route, "results", len(results),
		"download_seconds", int(p.now().Sub(start).Seconds()))
	reasons, answered := failures(results)
	total := len(results)
	for _, f := range reasons[:min(len(reasons), reasonsLogged)] {
		slog.Warn("analysis: batch requests failed", "batch", b.ID, "route", b.Route, "model", b.Model, "requests", f.requests,
			"of", total, "reason", f.reason)
	}
	// A batch sent before the account's credit was used up can come back
	// refused for it. That is known already as its reason, so its requests go
	// back one by one and the route needs no pause of its own.
	refused := slices.IndexFunc(results, func(r provider.BatchResult) bool { return errors.Is(r.Err, provider.ErrNoCredit) })
	if refused >= 0 {
		p.Providers.Observe(b.Provider, results[refused].Err)
	}
	if kind.Unanswered != nil {
		switch {
		case answered > 0:
			p.answered(b.Route)
		case len(reasons) == 1 && total >= unansweredMin && refused < 0:
			if err := kind.Unanswered(ctx, b, results, reasons[0].reason); err != nil {
				return true, fmt.Errorf("without an answer: %w", err)
			}
			results = nil
		}
	}
	// batch.collect_workers results are stored at once, each in its own
	// transaction (results are independent: one request each).
	var (
		mu            sync.Mutex
		next          int
		failed, tried int
		first         error
		wg            sync.WaitGroup
	)
	workers := max(1, min(p.Cfg.Batch.CollectWorkers, len(results)))
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				if next >= len(results) || ctx.Err() != nil {
					mu.Unlock()
					return
				}
				r := results[next]
				next++
				mu.Unlock()
				rctx, cancel := context.WithTimeout(ctx, resultTimeout)
				err := kind.Result(rctx, r)
				cancel()
				mu.Lock()
				tried++
				if err != nil {
					failed++
					if first == nil {
						first = fmt.Errorf("result %s: %w", r.ID, err)
					}
					if failed <= 3 {
						slog.Warn("analysis: batch result not stored; left for the batch's next try", "batch", b.ID, "route", b.Route,
							"request", r.ID, "err", err)
					}
				}
				if tried%progressEvery == 0 {
					slog.Info("analysis: batch collecting", "batch", b.ID, "route", b.Route, "tried", tried, "of", len(results),
						"not_stored", failed, "seconds", int(p.now().Sub(start).Seconds()))
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if tried < len(results) {
		return true, fmt.Errorf("stopped after %d of %d results (%d not stored): %w", tried, len(results), failed, ctx.Err())
	}
	if failed > 0 {
		return true, fmt.Errorf("%d of %d results not stored, left for the next try (first: %w)", failed, len(results), first)
	}
	stale, err := p.Store.StaleRequests(ctx, b.ID)
	if err != nil {
		return true, fmt.Errorf("requests without a result: %w", err)
	}
	for _, id := range stale {
		if err := kind.Missing(ctx, id); err != nil {
			return true, fmt.Errorf("request %s without a result: %w", id, err)
		}
	}
	slog.Info("analysis: batch collected", "batch", b.ID, "route", b.Route, "results", total,
		"seconds", int(p.now().Sub(start).Seconds()))
	return true, p.Store.EndBatch(ctx, b.ID, "ended", "")
}

// collectOne stores the result of a text request.
func (p *Pipeline) collectOne(ctx context.Context, r provider.BatchResult) error {
	id, err := uuid.Parse(r.ID)
	if err != nil {
		slog.Warn("analysis: batch result with a foreign id", "id", r.ID)
		return nil
	}
	req, err := p.Store.Request(ctx, id)
	if err != nil {
		return err
	}
	if req.Status != "submitted" {
		return nil // already handled (a re-poll after a crash)
	}
	if r.Err != nil {
		ametrics.Requests.WithLabelValues(req.Provider, req.Model, core.LaneBatch, "error").Inc()
		if errors.Is(r.Err, provider.ErrNoCredit) {
			return p.Store.AbortRequests(ctx, []uuid.UUID{id}, r.Err.Error(), registry.CreditRetry)
		}
		return p.Store.FailRequest(ctx, id, r.Err.Error(), p.Cfg.Limits.MaxAttempts)
	}
	byID, err := p.Store.ItemsByID(ctx, req.ContentIDs)
	if err != nil {
		return err
	}
	// Prompt order is kept; an item erased meanwhile becomes a placeholder
	// whose result is dropped (no index row).
	items := make([]core.Item, len(req.ContentIDs))
	for i, cid := range req.ContentIDs {
		if it, ok := byID[cid]; ok {
			items[i] = it
		} else {
			items[i] = core.Item{ContentID: cid}
		}
	}
	ametrics.Requests.WithLabelValues(req.Provider, req.Model, core.LaneBatch, "ok").Inc()
	s := sent{id: id, route: req.Route, lane: core.LaneBatch, provider: req.Provider, model: req.Model, fallback: req.Fallback,
		seen: req.MediaSeen}
	return p.handle(ctx, s, items, req.InputHashes, r.Response)
}

func (p *Pipeline) downSince(prov string) (time.Time, bool) {
	p.downMu.Lock()
	defer p.downMu.Unlock()
	t, ok := p.down[prov]
	return t, ok
}

func (p *Pipeline) markDown(prov string) {
	p.downMu.Lock()
	defer p.downMu.Unlock()
	if _, ok := p.down[prov]; !ok {
		p.down[prov] = p.now()
	}
}

func (p *Pipeline) markUp(prov string) {
	p.downMu.Lock()
	defer p.downMu.Unlock()
	delete(p.down, prov)
}

func flatten(gs []group) []core.Item {
	var out []core.Item
	for _, g := range gs {
		out = append(out, g.items...)
	}
	return out
}
