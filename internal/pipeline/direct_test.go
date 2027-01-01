package pipeline_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/breaker"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/registry"
)

// ownServer puts the comments on a server of our own that takes three requests
// at once. Its model has a price here (elsewhere it is paid by the token), and
// the day has no money.
func ownServer(c *config.Analysis) {
	c.Providers["own"] = config.Provider{Kind: "openai_compat", BaseURL: "http://own:8000/v1", Server: config.ServerVLLM, Concurrent: 3}
	r := c.Routes[core.RouteComment]
	r.Provider, r.Model = "own", "open-model"
	c.Routes[core.RouteComment] = r
	c.Pricing["open-model"] = config.ModelPrice{Input: 1000, Output: 1000, CacheRead: 1000}
	c.Budget.DailyUSD = 0.000001
	c.Batch.CommentsWait = 0
	c.Batch.SubmitEvery, c.Batch.PollEvery = time.Hour, 20*time.Millisecond
	c.Realtime.Poll = time.Millisecond
}

// inFlight counts the requests being answered, each of which takes a moment.
// The first ones wait until want of them are there, however slow the machine.
type inFlight struct {
	mu        sync.Mutex
	now, most int
	want      int
	down      bool
}

func (f *inFlight) ask(provider.Request) error {
	f.mu.Lock()
	if f.down {
		f.mu.Unlock()
		return &provider.Error{Retryable: true, Err: fmt.Errorf("dial: %w", provider.ErrUnavailable)}
	}
	f.now++
	f.most = max(f.most, f.now)
	f.mu.Unlock()
	for range 500 { // 10 seconds at most: then there are never so many
		f.mu.Lock()
		there := f.most >= f.want
		f.mu.Unlock()
		if there {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond) // time for one too many to show
	f.mu.Lock()
	f.now--
	f.mu.Unlock()
	return nil
}

// threads are n posts with a comment each.
func threads(n int) (items []*core.Item) {
	for i := range n {
		c := comment(1, fmt.Sprintf("الكهرباء مقطوعة %d", i))
		c.ContentID, c.ThreadID = fmt.Sprintf("fb:comment:t%d", i), fmt.Sprintf("fb:post:t%d", i)
		c.ParentID = c.ThreadID
		items = append(items, c)
	}
	return items
}

func (e *env) runUntil(t *testing.T, done func() bool) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() { _ = e.p.RunBatch(ctx); close(ended) }()
	deadline := time.Now().Add(20 * time.Second)
	for !done() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	stop()
	<-ended
	if !done() {
		t.Fatal("not done within 20 seconds")
	}
}

// TestDirect: the comments of a route on our own server are read all the time,
// as many requests side by side as it takes, and whatever the budget says.
func TestDirect(t *testing.T) {
	e := setup(t, ownServer)
	e.p.Providers.Add("own", e.primary, false, 0)
	e.p.Providers.SetConcurrent("own", 3)
	f := &inFlight{want: 3}
	e.primary.Fail = f.ask
	e.ingest(t, threads(14)...)
	read := func() bool { return e.count(t, `SELECT count(*) FROM analysis.analyses`) == 14 }
	e.runUntil(t, read)
	if f.most != 3 {
		t.Errorf("%d requests at once, want 3", f.most)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.provider_requests WHERE provider = 'own' AND lane = 'realtime' AND status = 'done' AND coalesce(cost_usd, 0) = 0`); n != 14 {
		t.Errorf("%d free requests, want 14", n)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.analysis_queue WHERE route = 'comment'`); n != 0 {
		t.Errorf("%d still wait", n)
	}
}

// TestDirectServerDown: while the server is away everything waits, and loses no
// try; stopping gives back what was claimed.
func TestDirectServerDown(t *testing.T) {
	e := setup(t, ownServer)
	e.p.Providers.Add("own", e.primary, false, 0)
	e.p.Providers.SetConcurrent("own", 3)
	f := &inFlight{down: true}
	e.primary.Fail = f.ask
	e.ingest(t, threads(30)...)
	e.runUntil(t, func() bool { return !e.p.Providers.Available("own") })
	waiting := `SELECT count(*) FROM analysis.analysis_queue WHERE route = 'comment' AND lease_until IS NULL AND request_id IS NULL AND attempts = 0`
	if n := e.count(t, waiting); n != 30 {
		t.Fatalf("%d comments wait untouched, want all 30", n)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.provider_requests`); n > 15 {
		t.Errorf("%d requests to a server that isn't there", n)
	}
	// An urgent one isn't claimed at all.
	if _, err := e.s.DB.Exec(context.Background(), `UPDATE analysis.analysis_queue SET lane = 'realtime', priority = 0, not_before = now()`); err != nil {
		t.Fatal(err)
	}
	if n, err := e.p.RealtimeOnce(context.Background()); n != 0 || err != nil {
		t.Fatalf("%d claimed, %v", n, err)
	}
}

// TestDirectServerBack: once the server is there again, a few single requests
// find that out, and then all go.
func TestDirectServerBack(t *testing.T) {
	e := setup(t, ownServer)
	reg, err := registry.New(nil, registry.WithBreaker(breaker.Config{MinEvents: 5, OpenRate: 0.5, Cooldown: 300 * time.Millisecond, ProbeSuccesses: 2}))
	if err != nil {
		t.Fatal(err)
	}
	e.p.Providers = reg
	reg.Add("own", e.primary, false, 0)
	reg.SetConcurrent("own", 3)
	f := &inFlight{down: true}
	e.primary.Fail = f.ask
	e.ingest(t, threads(40)...)
	var opened time.Time
	e.runUntil(t, func() bool {
		if opened.IsZero() && !reg.Available("own") {
			opened = time.Now()
		}
		if !opened.IsZero() && time.Since(opened) > 2*time.Second {
			f.mu.Lock()
			f.down = false
			f.mu.Unlock()
		}
		// Those that met the closed door wait two minutes.
		return e.count(t, `SELECT count(*) FROM analysis.analysis_queue WHERE route = 'comment' AND not_before <= now()`) == 0
	})
	failed := e.count(t, `SELECT count(*) FROM analysis.provider_requests WHERE status = 'failed'`)
	if failed < 5 || failed > 20 || e.count(t, `SELECT count(*) FROM analysis.analyses`) != 40-failed {
		t.Errorf("%d requests to a server that wasn't there", failed)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.analysis_queue WHERE attempts > 0`); n != 0 {
		t.Errorf("%d comments lost a try", n)
	}
}

// TestOwnServerFallback: what our own server can't read goes to a paid fallback
// only while the day has money for it.
func TestOwnServerFallback(t *testing.T) {
	for _, usd := range []float64{0.000001, 10} {
		e := setup(t, func(c *config.Analysis) {
			ownServer(c)
			r := c.Routes[core.RouteComment]
			r.FallbackProvider, r.FallbackModel = "fallback", "claude-haiku-5-5"
			c.Routes[core.RouteComment] = r
			c.Budget.DailyUSD = usd
		})
		e.p.Providers.Add("own", e.primary, false, 0)
		e.primary.Fail = func(provider.Request) error {
			return &provider.Error{Retryable: true, Status: 500, Err: errors.New("broken")}
		}
		e.ingest(t, threads(1)...)
		if _, err := e.s.DB.Exec(context.Background(), `UPDATE analysis.analysis_queue SET lane = 'realtime', priority = 1, not_before = now()`); err != nil {
			t.Fatal(err)
		}
		if _, err := e.p.RealtimeOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		want := 0
		if usd == 10 {
			want = 1
		}
		if n := e.count(t, `SELECT count(*) FROM analysis.analyses`); n != want || e.fallback.Calls() != want {
			t.Errorf("$%v a day: %d readings, %d paid requests, want %d", usd, n, e.fallback.Calls(), want)
		}
	}
}

// TestUrgentSideBySide: urgent comments go to our own server side by side too.
func TestUrgentSideBySide(t *testing.T) {
	e := setup(t, ownServer)
	e.p.Providers.Add("own", e.primary, false, 0)
	e.p.Providers.SetConcurrent("own", 3)
	f := &inFlight{want: 3}
	e.primary.Fail = f.ask
	e.ingest(t, threads(9)...)
	if _, err := e.s.DB.Exec(context.Background(), `UPDATE analysis.analysis_queue SET lane = 'realtime', priority = 0`); err != nil {
		t.Fatal(err)
	}
	if n, err := e.p.RealtimeOnce(context.Background()); n != 9 || err != nil || f.most != 3 {
		t.Fatalf("%d read, %d at once, %v", n, f.most, err)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.analyses`); n != 9 {
		t.Fatalf("%d readings", n)
	}
}

// TestNobodyThere: a request nobody could take costs its items no try, whoever
// the provider is.
func TestNobodyThere(t *testing.T) {
	e := setup(t, nil)
	e.primary.Fail = func(provider.Request) error { return &provider.Error{Retryable: true, Err: provider.ErrUnavailable} }
	e.ingest(t, threads(2)...)
	if _, err := e.s.DB.Exec(context.Background(), `UPDATE analysis.analysis_queue SET lane = 'realtime', priority = 0, not_before = now()`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.p.RealtimeOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.analysis_queue WHERE attempts = 0 AND lease_until IS NULL AND not_before > now()`); n != 2 {
		t.Fatalf("%d wait without a try lost, want 2", n)
	}
}
