// Package registry builds the configured providers and wraps every call
// with a rate limiter and a circuit breaker per provider. The limiter is
// per process unless a LimiterFunc shares it (WithLimiters).
package registry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/breaker"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/anthropic"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/fake"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/openaicompat"
)

// Limiter waits until a request may be sent.
type Limiter interface {
	Wait(ctx context.Context) error
}

// LimiterFunc builds the limiter of a provider allowed rps requests a
// second.
type LimiterFunc func(provider string, rps float64) Limiter

// Option configures a Registry.
type Option func(*Registry)

// WithLimiters replaces the per-process limiters, e.g. by limits shared
// across processes.
func WithLimiters(f LimiterFunc) Option { return func(r *Registry) { r.newLimiter = f } }

// Registry holds the providers by configured name.
type Registry struct {
	providers  map[string]provider.Provider
	batch      map[string]bool
	limiters   map[string]Limiter
	newLimiter LimiterFunc
	// slots holds a place for each request a provider with a limit takes at
	// once (SetConcurrent).
	slots    map[string]chan struct{}
	breakers *breaker.Set
	now      func() time.Time

	creditMu sync.Mutex
	// noCredit holds, for each provider whose account has no credit, when it
	// is next asked.
	noCredit map[string]time.Time
}

// WithBreaker sets when a provider that fails is left alone, and for how long.
func WithBreaker(c breaker.Config) Option {
	return func(r *Registry) { r.breakers = breaker.New(c) }
}

// CreditRetry is how long nobody asks a provider whose account has no credit.
// Then one request goes out, and once one is taken, all do.
const CreditRetry = 5 * time.Minute

// localLimiter limits one process: rps a second, bursts of rps.
func localLimiter(_ string, rps float64) Limiter {
	return rate.NewLimiter(rate.Limit(rps), max(1, int(rps)))
}

// ErrUnavailable means the provider's circuit breaker is open.
var ErrUnavailable = &provider.Error{Retryable: true, Err: fmt.Errorf("provider unavailable (circuit open)")}

// New builds every configured provider.
func New(cfg map[string]config.Provider, opts ...Option) (*Registry, error) {
	r := &Registry{providers: map[string]provider.Provider{}, batch: map[string]bool{}, limiters: map[string]Limiter{},
		slots: map[string]chan struct{}{}, newLimiter: localLimiter, breakers: breaker.New(breaker.Config{MinEvents: 10, OpenRate: 0.5}), now: time.Now,
		noCredit: map[string]time.Time{}}
	for _, o := range opts {
		o(r)
	}
	// A provider's circuit decides whether its batches are sent: say when
	// it changes, so a lane held back by it is seen.
	r.breakers.OnChange = func(name string, from, to breaker.State) {
		slog.Warn("analysis: provider circuit changed", "provider", name, "from", from.String(), "to", to.String())
	}
	names := make([]string, 0, len(cfg))
	for n := range cfg {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		c := cfg[name]
		// A hosted API without a key would fail every call: leave it out,
		// so a route's fallback is only used once its key is set. Self-
		// hosted servers (plain http, no key) are kept.
		if c.APIKey == "" && (c.Kind == "anthropic" || (c.Kind == "openai_compat" && strings.HasPrefix(c.BaseURL, "https://"))) {
			slog.Info("analysis: provider has no API key, not used", "provider", name)
			continue
		}
		var p provider.Provider
		switch c.Kind {
		case "anthropic":
			p = anthropic.New(anthropic.Config{Name: name, APIKey: c.APIKey, BaseURL: c.BaseURL, Timeout: c.Timeout, MaxRetries: c.MaxRetries})
		case "openai_compat":
			p = openaicompat.New(openaicompat.Config{Name: name, BaseURL: c.BaseURL, BaseURLs: c.BaseURLs, APIKey: c.APIKey,
				Timeout: c.Timeout, MaxRetries: c.MaxRetries, TranscribeModel: c.TranscribeModel, VLLM: c.Own()})
		case "fake":
			p = fake.New(name)
		default:
			return nil, fmt.Errorf("provider %s: unknown kind %q", name, c.Kind)
		}
		r.Add(name, p, c.Batch || c.Kind == "fake", c.RPS)
		r.SetConcurrent(name, c.Concurrent)
	}
	return r, nil
}

// Add registers a provider (tests use it to install fakes).
func (r *Registry) Add(name string, p provider.Provider, useBatch bool, rps float64) {
	r.providers[name] = p
	r.batch[name] = useBatch
	if rps > 0 {
		r.limiters[name] = r.newLimiter(name, rps)
	} else {
		delete(r.limiters, name)
	}
}

// SetConcurrent lets at most n requests go to the provider at once (0: no
// limit). Those beyond it wait for their turn, in the order they came.
func (r *Registry) SetConcurrent(name string, n int) {
	if n > 0 {
		r.slots[name] = make(chan struct{}, n)
	} else {
		delete(r.slots, name)
	}
}

// Has reports whether a provider is configured (and has its key).
func (r *Registry) Has(name string) bool {
	_, ok := r.providers[name]
	return ok
}

// Get returns a provider.
func (r *Registry) Get(name string) (provider.Provider, bool) {
	p, ok := r.providers[name]
	return p, ok
}

// Batcher returns the provider's batch API when it has one and the config
// enables it.
func (r *Registry) Batcher(name string) (provider.Batcher, bool) {
	if !r.batch[name] {
		return nil, false
	}
	b, ok := r.providers[name].(provider.Batcher)
	return b, ok
}

// Transcriber returns the provider's speech-to-text, if any.
func (r *Registry) Transcriber(name string) (provider.Transcriber, bool) {
	t, ok := r.providers[name].(provider.Transcriber)
	return t, ok
}

// Available reports whether the provider takes requests now: its circuit is
// not open, and its account isn't known to have no credit.
func (r *Registry) Available(name string) bool {
	return r.Has(name) && !r.breakers.IsOpen(name) && !r.NoCredit(name)
}

// Trying reports whether the provider is being tried again after an outage: one
// request at a time goes to it, and every other one is refused.
func (r *Registry) Trying(name string) bool { return r.breakers.State(name) == breaker.HalfOpen }

// NoCredit reports whether the provider's account has no credit and it isn't
// time yet to ask again. Nobody needs to get a request ready then.
func (r *Registry) NoCredit(name string) bool {
	r.creditMu.Lock()
	defer r.creditMu.Unlock()
	return r.now().Before(r.noCredit[name])
}

// mayAsk reports whether a request may go out as far as the account's credit
// goes. Without credit, that is one every CreditRetry.
func (r *Registry) mayAsk(name string) bool {
	r.creditMu.Lock()
	defer r.creditMu.Unlock()
	next, without := r.noCredit[name]
	if !without {
		return true
	}
	if r.now().Before(next) {
		return false
	}
	r.noCredit[name] = r.now().Add(CreditRetry)
	return true
}

// credit takes in what an outcome says about the account's credit.
func (r *Registry) credit(name string, err error) {
	r.creditMu.Lock()
	defer r.creditMu.Unlock()
	_, without := r.noCredit[name]
	switch {
	case errors.Is(err, provider.ErrNoCredit):
		r.noCredit[name] = r.now().Add(CreditRetry)
		ametrics.ProviderNoCredit.WithLabelValues(name).Set(float64(r.now().Unix()))
		if !without {
			slog.Error("analysis: the provider's account has no credit left; everything it would read waits, without losing a try",
				"provider", name, "asked_again_every", CreditRetry.String(), "err", err)
		}
	case err == nil && without:
		delete(r.noCredit, name)
		slog.Warn("analysis: the provider takes paid requests again", "provider", name)
	}
}

// Complete calls a provider through its limiter and breaker.
func (r *Registry) Complete(ctx context.Context, name string, req provider.Request) (*provider.Response, error) {
	p, ok := r.providers[name]
	if !ok {
		return nil, fmt.Errorf("provider %s not configured", name)
	}
	// The wait for a place comes first: whether the provider takes requests is
	// asked when the request can go.
	if s := r.slots[name]; s != nil {
		select {
		case s <- struct{}{}:
			defer func() { <-s }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if !r.mayAsk(name) {
		return nil, provider.ErrNoCredit
	}
	if !r.breakers.Allow(name) {
		return nil, ErrUnavailable
	}
	if l := r.limiters[name]; l != nil {
		if err := l.Wait(ctx); err != nil {
			return nil, err
		}
	}
	resp, err := p.Complete(ctx, req)
	r.Observe(name, err)
	return resp, err
}

// Observe feeds a call outcome to the provider's breaker: only retryable
// failures (outages, overload) count; a rejected request says nothing about
// the provider's health. It also says whether the account has credit.
func (r *Registry) Observe(name string, err error) {
	if err != nil && ctxErr(err) {
		return
	}
	r.credit(name, err)
	r.breakers.Observe(name, err != nil && provider.Retryable(err))
}

func ctxErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
