package pipeline

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/run"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// atOnce is how many requests the provider takes at once (0: it names none,
// and a route's requests go one after another).
func (p *Pipeline) atOnce(prov string) int { return p.Cfg.Providers[prov].Concurrent }

// own reports whether the provider is a server of our own, whose readings cost
// nothing by the token.
func (p *Pipeline) own(prov string) bool { return p.Cfg.Providers[prov].Own() }

// direct reports whether the route's batch lane is read by RunDirect, not by
// the batch rounds: its provider has no batch API, and takes several requests
// at once.
func (p *Pipeline) direct(route string) bool {
	rc, ok := p.Cfg.Routes[route]
	if !ok || !rc.On() || p.atOnce(rc.Provider) == 0 {
		return false
	}
	_, batches := p.Providers.Batcher(rc.Provider)
	return !batches
}

// directRequests is about how many requests' items a round of RunDirect claims
// for each one the provider takes at once: enough that small groups find
// company, few enough that the round is read before its lease ends.
const directRequests = 4

// directLease is how long a round of RunDirect has its items. Shorter than a
// batch round's: what is leased for longer than that and isn't in a batch is
// taken for stranded, and given back (store.ReleaseStrandedBatch).
func (p *Pipeline) directLease() time.Duration { return p.submitLease() * 9 / 10 }

// RunDirect reads the batch lane of the routes whose provider has no batch API
// but takes several requests at once (analysis.providers.<name>.concurrent): all
// the time, and so many side by side. It returns at once without such a route.
func (p *Pipeline) RunDirect(ctx context.Context) {
	var wg sync.WaitGroup
	for _, route := range routeOrder {
		if p.direct(route) {
			wg.Go(func() { p.directRoute(ctx, route) })
		}
	}
	wg.Wait()
}

// directRoute hands the route's requests to as many readers as its provider
// takes at once. The next round is claimed as the last request of the one
// before is taken, so no reader waits for the slowest answer of a round.
func (p *Pipeline) directRoute(ctx context.Context, route string) {
	work := make(chan group)
	var wg sync.WaitGroup
	for range p.atOnce(p.Cfg.Routes[route].Provider) {
		wg.Go(func() {
			for g := range work {
				if err := p.RunGroup(ctx, g, core.LaneBatch); err != nil && ctx.Err() == nil {
					slog.Warn("analysis: a request of the direct loop", "route", route, "err", err)
				}
			}
		})
	}
	defer wg.Wait()
	defer close(work)
	idle := &run.Idle{Min: max(p.Cfg.Realtime.Poll, time.Second), Max: max(p.Cfg.Batch.PollEvery, time.Second)}
	for ctx.Err() == nil {
		n, err := p.directRound(ctx, route, work)
		if err != nil && ctx.Err() == nil {
			slog.Warn("analysis: direct round", "route", route, "err", err)
		}
		if n > 0 && err == nil {
			idle.Busy()
			continue
		}
		idle.Wait(ctx)
	}
}

// directRound claims some of the route's items and hands their requests to
// work, the platforms taking turns. It returns the items handed over; what it
// can't hand over goes back to the queue at once, without losing a try.
func (p *Pipeline) directRound(ctx context.Context, route string, work chan<- group) (n int, err error) {
	rc := p.Cfg.Routes[route]
	if !p.Providers.Available(rc.Provider) {
		return 0, nil // down, or without credit: everything waits where it is
	}
	start := p.now()
	per := p.Cfg.Grouping.MaxItems
	if k := p.Cfg.Grouping.PackItems; k > 0 {
		per = k
	}
	// Back after an outage, or not: one request finds out, before the others
	// are claimed for nothing.
	trying := p.Providers.Trying(rc.Provider)
	most := p.atOnce(rc.Provider) * directRequests * max(per, 1)
	if trying {
		most = 1
	}
	ctx, claimed, size, err := p.claimRound(ctx, route, most, p.directLease())
	if err != nil || len(claimed) == 0 {
		return 0, err
	}
	back := func(items []core.Item) error {
		if len(items) == 0 {
			return nil
		}
		return p.Store.ReleaseUnsent(context.WithoutCancel(ctx), ids(items), route, 0)
	}
	if claimed, err = p.topUp(ctx, route, claimed, min(size, p.Cfg.Batch.TopUpItems), p.directLease()); err != nil {
		_ = back(claimedItems(claimed))
		return 0, err
	}
	requests := 0
	sampleUSD := 0.0
	if p.Store.SampleFirst > 0 {
		sampleUSD = math.Inf(1) // no money is at stake
	}
	queue := newTurns(p.Groups(ctx, route, claimed), nil, p.Cfg.Batch.PostsFirst && route == core.RouteComment, sampleUSD)
	for {
		g, ok := queue.next()
		if !ok {
			break
		}
		if trying {
			// 0: the next one waits a moment, whatever came of this one.
			return 0, errors.Join(p.RunGroup(ctx, g, core.LaneBatch), back(flatten(queue.rest())))
		}
		// A server slower than thought, or gone: the rest is claimed again
		// rather than read while its lease runs out, and then twice.
		if late := p.now().Sub(start) > p.directLease()/2; late || !p.Providers.Available(rc.Provider) {
			rest := flatten(append(queue.rest(), g))
			slog.Info("analysis: direct round cut short", "route", route, "items_given_back", len(rest), "half_the_lease_gone", late)
			return n, back(rest)
		}
		select {
		case work <- g:
			queue.paid(g, float64(len(g.items)))
			n, requests = n+len(g.items), requests+1
		case <-ctx.Done():
			return n, back(flatten(append(queue.rest(), g)))
		}
	}
	slog.Info("analysis: direct round", "route", route, "items", n, "requests", requests, "seconds", int(p.now().Sub(start).Seconds()))
	return n, nil
}

// claimRound claims up to most of the route's batch-lane items (0: as many as
// the open money pays for), shared across the platforms waiting, so a new
// collector's items aren't held behind an older backlog, and the recently
// published first (store.ClaimShared). size is how many the round may have with
// those it is topped up with. The context returned narrows what else the round
// claims to what today's spend leaves room for.
func (p *Pipeline) claimRound(ctx context.Context, route string, most int, lease time.Duration) (_ context.Context, _ []store.Claimed, size int, err error) {
	size = most
	if !p.own(p.Cfg.Routes[route].Provider) {
		if ctx, err = p.withinShares(ctx, route); err != nil {
			return ctx, nil, 0, err
		}
		// Old text has money of its own while the line for it pays.
		if slices.Contains(oldLineRoutes, route) {
			if pays, err := p.Budget.LinePays(ctx, store.LineOld); err != nil {
				return ctx, nil, 0, err
			} else if pays {
				ctx = store.NoHistory(ctx)
			}
		}
		if size, err = p.roundSize(ctx, route); err != nil {
			return ctx, nil, 0, err
		}
		if most > 0 {
			size = min(size, most)
		}
	}
	claimed, err := p.Store.ClaimShared(ctx, core.LaneBatch, route, min(size, p.Cfg.Batch.MaxItems), lease, p.Cfg.Batch.RecentFirst)
	return ctx, claimed, size, err
}
