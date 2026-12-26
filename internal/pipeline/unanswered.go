package pipeline

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

const (
	// unansweredMin is the fewest requests a batch must have held for its
	// failing whole, for one reason, to be no fault of its texts. Of fewer,
	// every text could be the reason, and its tries must end some day.
	unansweredMin = 10
	// unansweredPause is how long a route sends no batch after one came back
	// so. An answered batch ends it, and so does a restart, as after a
	// changed setting.
	unansweredPause = 15 * time.Minute
	// reasonsLogged is how many of a batch's reasons are logged, the most
	// frequent first.
	reasonsLogged = 3
)

// failure is why requests of a batch failed, and how many did.
type failure struct {
	reason   string
	requests int
}

// failures counts a batch's failed requests by reason, the most frequent
// first, and those answered. The reasons are the provider's words about a
// request.
func failures(results []provider.BatchResult) (failed []failure, answered int) {
	n := map[string]int{}
	for _, r := range results {
		if r.Err != nil {
			reason := []rune(r.Err.Error())
			n[string(reason[:min(len(reason), 300)])]++
		} else {
			answered++
		}
	}
	for reason, requests := range n {
		failed = append(failed, failure{reason, requests})
	}
	slices.SortFunc(failed, func(a, b failure) int {
		return cmp.Or(cmp.Compare(b.requests, a.requests), cmp.Compare(a.reason, b.reason))
	})
	return failed, answered
}

// unanswered gives a batch's items back without counting a try, when every
// request of it failed for one reason: what all requests share is at fault
// (the schema, the account, the provider), not the texts. On 27 Dec the
// topic list grew from 158 to 478, every text batch failed whole, and each
// round took one of the texts' five tries. The route's batches then pause.
func (p *Pipeline) unanswered(ctx context.Context, b store.OpenBatch, results []provider.BatchResult, reason string) error {
	ids := make([]uuid.UUID, 0, len(results))
	for _, r := range results {
		if id, err := uuid.Parse(r.ID); err == nil {
			ids = append(ids, id)
		}
	}
	if err := p.Store.AbortRequests(ctx, ids, "batch unanswered: "+reason, unansweredPause); err != nil {
		return err
	}
	ametrics.Requests.WithLabelValues(b.Provider, b.Model, core.LaneBatch, "error").Add(float64(len(ids)))
	ametrics.BatchUnanswered.WithLabelValues(b.Route).Set(1)
	until := p.now().Add(unansweredPause)
	p.downMu.Lock()
	p.paused[b.Route] = until
	p.downMu.Unlock()
	slog.Error("analysis: a whole batch came back without an answer; no try counted, the route's batches pause", "batch", b.ID,
		"route", b.Route, "model", b.Model, "requests", len(ids), "reason", reason, "until", until.Format(time.RFC3339))
	return nil
}

// answered ends the route's pause: the provider takes its requests. After a
// changed setting an older batch can still come back unanswered.
func (p *Pipeline) answered(route string) {
	ametrics.BatchUnanswered.WithLabelValues(route).Set(0)
	p.downMu.Lock()
	defer p.downMu.Unlock()
	delete(p.paused, route)
}

// batchesPaused reports whether the route sends no batch now, because its
// last one came back without an answer.
func (p *Pipeline) batchesPaused(route string) bool {
	p.downMu.Lock()
	defer p.downMu.Unlock()
	return p.now().Before(p.paused[route])
}
