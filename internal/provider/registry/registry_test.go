package registry

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/fake"
)

func TestKeylessHostedProvidersAreLeftOut(t *testing.T) {
	r, err := New(map[string]config.Provider{
		"anthropic":    {Kind: "anthropic"},
		"anthropic-ok": {Kind: "anthropic", APIKey: "k"},
		"gemini":       {Kind: "openai_compat", BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai"},
		"whisper":      {Kind: "openai_compat", BaseURL: "http://whisper:8000/v1"},
		"fake":         {Kind: "fake"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"anthropic": false, "anthropic-ok": true, "gemini": false, "whisper": true, "fake": true} {
		if r.Has(name) != want {
			t.Errorf("Has(%s) = %v, want %v", name, r.Has(name), want)
		}
		// A provider left out is unavailable, so its route falls back.
		if r.Available(name) != want {
			t.Errorf("Available(%s) = %v, want %v", name, r.Available(name), want)
		}
	}
}

type countingLimiter struct{ waits int }

func (c *countingLimiter) Wait(context.Context) error { c.waits++; return nil }

// The service passes limits shared across processes (WithLimiters); every
// call to a provider with an rps then waits on that limiter.
func TestCallsWaitOnTheSharedLimiter(t *testing.T) {
	shared := map[string]*countingLimiter{}
	var rpsSeen float64
	r, err := New(map[string]config.Provider{"fake": {Kind: "fake", RPS: 7}, "free": {Kind: "fake"}},
		WithLimiters(func(name string, rps float64) Limiter {
			rpsSeen = rps
			shared[name] = &countingLimiter{}
			return shared[name]
		}))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := shared["free"]; ok || rpsSeen != 7 {
		t.Fatalf("limiters built: %v, rps %v", shared, rpsSeen)
	}
	for range 3 {
		if _, err := r.Complete(context.Background(), "fake", provider.Request{ID: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	if shared["fake"].waits != 3 {
		t.Fatalf("%d waits on the shared limiter, want 3", shared["fake"].waits)
	}
}

// asked counts the requests that reach it and answers them with err.
type asked struct {
	provider.Provider
	n   int
	err error
}

func (a *asked) Complete(context.Context, provider.Request) (*provider.Response, error) {
	a.n++
	return &provider.Response{}, a.err
}

// TestNoCredit: once a provider says its account has no credit, nobody asks
// it for a while, then one request at a time does, and the first one taken
// lets all go again. Neither its circuit opens nor another provider's pauses.
func TestNoCredit(t *testing.T) {
	r, err := New(nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	r.now = func() time.Time { return now }
	p, other := &asked{err: &provider.Error{Status: 400, NoCredit: true, Err: errors.New("balance")}}, &asked{}
	r.Add("p", p, false, 0)
	r.Add("other", other, false, 0)
	ask := func(name string) error {
		_, err := r.Complete(context.Background(), name, provider.Request{})
		return err
	}
	for range 30 {
		if err := ask("p"); !errors.Is(err, provider.ErrNoCredit) {
			t.Fatalf("got %v, want no credit", err)
		}
	}
	if p.n != 1 || r.Available("p") || !r.NoCredit("p") {
		t.Fatalf("asked %d times, available %v; want once, and not", p.n, r.Available("p"))
	}
	if err := ask("other"); err != nil || !r.Available("other") || r.NoCredit("other") {
		t.Fatalf("the other provider pauses too: %v", err)
	}
	if got := testutil.ToFloat64(ametrics.ProviderNoCredit.WithLabelValues("p")); got != float64(now.Unix()) {
		t.Errorf("last seen without credit at %v, want %v", got, now.Unix())
	}

	// Asked again, still nothing: it waits as long once more.
	now = now.Add(CreditRetry)
	if !r.Available("p") {
		t.Fatal("not available when it is time to ask again")
	}
	_, _ = ask("p"), ask("p")
	if p.n != 2 || r.Available("p") {
		t.Fatalf("asked %d times, want twice", p.n)
	}

	// An outage in between says nothing about the credit.
	now = now.Add(CreditRetry)
	p.err = &provider.Error{Status: 500, Retryable: true, Err: errors.New("down")}
	_, _ = ask("p"), ask("p")
	if p.n != 3 || !r.NoCredit("p") {
		t.Fatalf("asked %d times, want three", p.n)
	}

	// Topped up.
	now = now.Add(CreditRetry)
	p.err = nil
	for range 3 {
		if err := ask("p"); err != nil {
			t.Fatal(err)
		}
	}
	if p.n != 6 || !r.Available("p") {
		t.Fatalf("asked %d times, want six", p.n)
	}
}

// TestConcurrent: no more requests than the provider takes go out at once, and
// one whose caller stops waiting leaves its place to the next.
func TestConcurrent(t *testing.T) {
	r, err := New(map[string]config.Provider{"fake": {Kind: "fake", Concurrent: 2}})
	if err != nil {
		t.Fatal(err)
	}
	p, _ := r.Get("fake")
	hold, started := make(chan struct{}), make(chan struct{}, 9)
	p.(*fake.Provider).Fail = func(provider.Request) error { started <- struct{}{}; <-hold; return nil }
	done := make(chan error, 4)
	for range 3 {
		go func() { _, err := r.Complete(context.Background(), "fake", provider.Request{ID: "x"}); done <- err }()
	}
	<-started
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := r.Complete(ctx, "fake", provider.Request{ID: "late"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a fourth request while two are out: %v", err)
	}
	if len(started) != 0 {
		t.Fatal("a third request went out")
	}
	close(hold)
	for range 3 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}
