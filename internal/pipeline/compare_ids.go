package pipeline

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// RouteCompare is the comparison's line in the day's spend: it has no cap of
// its own, only the day's (analysis.budget.daily_usd).
const RouteCompare = "topics_compare"

// comparers is how many requests of a comparison run at once.
const comparers = 4

// Way is one way of asking for the same readings.
type Way struct {
	// IDs is how the schema lists the topic IDs (analysis.topics.schema_ids).
	IDs prompt.TopicIDs
	// FirstPage names the first text's page for the whole request, as the
	// posts' route did until 29 December 2026.
	FirstPage bool
}

func (w Way) String() string {
	if w.FirstPage {
		return "first page for all"
	}
	return string(w.IDs)
}

// TopicIDsTrial reads the same texts several times, each time asked another
// Way. The
// requests are production's own, grouped and masked the same way; the answers
// go through the same checks. Nothing is stored but what the requests cost.
type TopicIDsTrial struct {
	P *Pipeline
	// Ways are asked one after the other. The same way twice measures how
	// far two equal readings differ.
	Ways []Way
	// MaxUSD ends the trial once it has cost this much.
	MaxUSD float64
	mu     sync.Mutex
	spent  float64
}

// TrialText is one text's readings, by the trial's ways (nil: no usable
// answer). Texts of one Request were read together, so their differences
// aren't independent.
type TrialText struct {
	Request int
	Results []*core.Result
	// OtherPage: the first text of its request is of another page; Brands
	// are what the registry finds in that page's name.
	OtherPage bool
	Brands    []string
}

// TrialWay is what one way of asking took.
type TrialWay struct {
	Way              Way
	Requests, Failed int
	Usage            provider.Usage
	USD              float64
	Problems         prompt.Problems
}

// Groups packs texts read before into requests, as the route does.
func (t *TopicIDsTrial) Groups(ctx context.Context, route string, items []core.Item) []group {
	cs := make([]store.Claimed, len(items))
	for i, it := range items {
		cs[i] = store.Claimed{Item: it, Route: route, Priority: core.PriorityNormal}
	}
	return t.P.Groups(ctx, route, cs)
}

// Estimate is what reading the texts in every way will cost, at real-time
// prices.
func (t *TopicIDsTrial) Estimate(ctx context.Context, route string, items []core.Item) (float64, error) {
	var usd float64
	for _, g := range t.Groups(ctx, route, items) {
		b, err := t.P.build(ctx, g, t.P.Cfg.Routes[route].Model)
		if err != nil {
			return 0, err
		}
		once, _ := t.P.estimate(ctx, route, b, false)
		usd += once * float64(len(t.Ways))
	}
	return usd, nil
}

// Run reads the texts of one route in every way.
func (t *TopicIDsTrial) Run(ctx context.Context, route string, items []core.Item) ([]TrialText, []TrialWay, error) {
	groups := t.Groups(ctx, route, items)
	first := make([]int, len(groups)) // each group's first text in texts
	var texts []TrialText
	for i, g := range groups {
		first[i] = len(texts)
		lead := g.items[0]
		var brands []string
		for _, m := range t.P.Entities().Find(lead.SourceName) {
			brands = append(brands, m.EntityID)
		}
		for _, it := range g.items {
			x := TrialText{Request: i, Results: make([]*core.Result, len(t.Ways))}
			if it.SourceID != lead.SourceID {
				x.OtherPage, x.Brands = true, brands
			}
			texts = append(texts, x)
		}
	}
	ways := make([]TrialWay, len(t.Ways))
	for w, way := range t.Ways {
		ways[w].Way = way
		read := func(i int) error {
			got, err := t.ask(ctx, groups[i], &ways[w])
			for j, r := range got {
				texts[first[i]+j].Results[w] = &r
			}
			return err
		}
		// The first request alone writes the way's cache, for the others to
		// read.
		if err := t.each(len(groups), read); err != nil {
			return nil, nil, err
		}
	}
	// A follower has no answer of its own (dedup.go): the text counts once.
	own := texts[:0]
	for i, g := range groups {
		hashes := make([][]byte, len(g.items))
		for j := range g.items {
			hashes[j] = g.items[j].InputHash()
		}
		for j, lead := range leaders(g.route, g.items, hashes) {
			if lead == j {
				own = append(own, texts[first[i]+j])
			}
		}
	}
	return own, ways, nil
}

// each runs fn for 0 to n-1: the first alone, then several at once.
func (t *TopicIDsTrial) each(n int, fn func(int) error) error {
	if n == 0 {
		return nil
	}
	if err := fn(0); err != nil {
		return err
	}
	var wg sync.WaitGroup
	errs := make(chan error, comparers)
	next := make(chan int)
	for range comparers {
		wg.Go(func() {
			var failed error
			for i := range next {
				if failed == nil {
					failed = fn(i)
				}
			}
			if failed != nil {
				errs <- failed
			}
		})
	}
	for i := 1; i < n; i++ {
		next <- i
	}
	close(next)
	wg.Wait()
	close(errs)
	return <-errs
}

// underFirstPage is a group with every text under its first one's page.
func underFirstPage(g group) group {
	g.items = slices.Clone(g.items)
	for i := range g.items {
		g.items[i].SourceID, g.items[i].SourceName = g.items[0].SourceID, g.items[0].SourceName
	}
	return g
}

// ask sends one request the given way and returns its readings by the texts'
// places. A request that fails is counted; only a spent limit ends the trial.
func (t *TopicIDsTrial) ask(ctx context.Context, g group, w *TrialWay) (map[int]core.Result, error) {
	t.mu.Lock()
	spent := t.spent
	t.mu.Unlock()
	if spent >= t.MaxUSD {
		return nil, fmt.Errorf("stopped: the comparison has cost $%.2f, its limit is $%.2f", spent, t.MaxUSD)
	}
	rc := t.P.Cfg.Routes[g.route]
	if w.Way.FirstPage {
		g = underFirstPage(g)
	}
	b, err := t.P.build(ctx, g, rc.Model)
	if err != nil {
		return nil, err
	}
	b.req.ID = uuid.NewString()
	// As build chooses it, with the way's IDs.
	b.req.Schema = prompt.TextSchema(t.P.Taxonomy(), g.route == core.RoutePost || allPosts(g.items) && g.route != core.RouteComment, w.Way.IDs)
	start := time.Now()
	resp, err := t.P.Providers.Complete(ctx, rc.Provider, b.req)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	t.mu.Lock()
	w.Requests++
	if err != nil {
		w.Failed++
		t.mu.Unlock()
		slog.Warn("analysis: a request of the comparison failed", "route", g.route, "way", w.Way, "err", err)
		return nil, nil
	}
	t.mu.Unlock()
	cost := t.P.Pricing.Cost(rc.Model, resp.Usage, false)
	if err := t.record(ctx, b.req.ID, rc.Provider, rc.Model, resp, cost, time.Since(start)); err != nil {
		return nil, err // unrecorded, the day's spend would miss it
	}
	var want []int
	for i, lead := range leaders(g.route, g.items, b.hashes) {
		if lead == i {
			want = append(want, i)
		}
	}
	var got map[int]core.Result
	var probs prompt.Problems
	if !resp.Refused {
		got, _, probs, err = prompt.ParseText(resp.Text, want, t.P.Taxonomy(), t.P.Entities())
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.spent += cost
	w.USD += cost
	w.Usage.InputTokens += resp.Usage.InputTokens
	w.Usage.OutputTokens += resp.Usage.OutputTokens
	w.Usage.CacheReadTokens += resp.Usage.CacheReadTokens
	w.Usage.CacheWriteTokens += resp.Usage.CacheWriteTokens
	if resp.Refused || err != nil {
		w.Failed++
		return nil, nil
	}
	w.Problems.InvalidTopics += probs.InvalidTopics
	w.Problems.InvalidParents += probs.InvalidParents
	return got, nil
}

// record keeps what a request cost, so the day's spend holds it. Its content
// is no text of the queue.
func (t *TopicIDsTrial) record(ctx context.Context, id, prov, model string, resp *provider.Response, cost float64, took time.Duration) error {
	rid, err := uuid.Parse(id)
	if err != nil {
		return err
	}
	if err := t.P.Store.StartRequest(ctx, store.RequestRow{ID: rid, Route: RouteCompare, Lane: core.LaneRealtime, Provider: prov,
		Model: model, ContentIDs: []string{"topics:compare"}, InputHashes: [][]byte{{}}, EstCostUSD: cost}); err != nil {
		return err
	}
	if _, err := t.P.Store.WriteResults(ctx, nil, store.RequestOutcome{ID: rid, Provider: prov, Model: model,
		Usage:   [4]int{resp.Usage.InputTokens, resp.Usage.OutputTokens, resp.Usage.CacheReadTokens, resp.Usage.CacheWriteTokens},
		CostUSD: cost, LatencyMS: int(took.Milliseconds())}); err != nil {
		return err
	}
	ametrics.CostUSD.WithLabelValues(model, RouteCompare).Add(cost)
	return nil
}
