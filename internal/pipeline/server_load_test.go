package pipeline_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
)

// TestServerLoad: the test sends made-up comments with the real instructions, as
// many requests at once as asked for, whatever the provider's own limit is, and
// keeps nothing.
func TestServerLoad(t *testing.T) {
	e := setup(t, ownServer)
	e.p.Providers.Add("own", e.primary, false, 0)
	e.p.Providers.SetConcurrent("own", 3)
	f := &inFlight{want: 5}
	var seen []provider.Request
	e.primary.Fail = func(r provider.Request) error {
		f.mu.Lock()
		seen = append(seen, r)
		f.mu.Unlock()
		return f.ask(r)
	}
	l := pipeline.ServerLoad{P: e.p, Provider: "own", Model: "open-model", Comments: 20, Seed: 1}
	got, err := l.Level(context.Background(), 5, 15)
	if err != nil {
		t.Fatal(err)
	}
	if got.Requests != 15 || got.Failed != 0 || got.Asked != 300 || got.Unread != 0 || f.most != 5 {
		t.Errorf("%+v, %d at once", got, f.most)
	}
	if got.PerSecond <= 0 || got.Median < 30*time.Millisecond || got.Slow < got.Median || got.CommentsPerDay() <= 0 || got.TokensPerComment() <= 0 {
		t.Errorf("%+v", got)
	}
	users := map[string]bool{}
	for _, r := range seen {
		users[r.User] = true
		if r.System != seen[0].System || !strings.Contains(r.System, "TAXONOMY") || r.Schema == nil || r.Model != "open-model" || strings.Contains(r.User, "%") {
			t.Fatalf("a request: %+v", r)
		}
	}
	if len(users) != 15 {
		t.Errorf("%d different requests, want 15: the server must not know them", len(users))
	}
	if n := e.count(t, `SELECT (SELECT count(*) FROM analysis.provider_requests) + (SELECT count(*) FROM analysis.analyses)`); n != 0 {
		t.Errorf("%d rows kept, want none", n)
	}

	f.down = true
	if got, err := l.Level(context.Background(), 2, 4); err != nil || got.Failed != 4 || !errors.Is(got.Err, provider.ErrUnavailable) {
		t.Errorf("a server that is down: %+v, %v", got, err)
	}
	// Nobody else's server is loaded, and no money spent.
	l.Provider = "anthropic"
	if _, err := l.Level(context.Background(), 1, 1); err == nil {
		t.Error("a paid provider was asked")
	}
}

// TestPace: the pace is that of the time when every place was taken.
func TestPace(t *testing.T) {
	at := func(s int) time.Time { return time.Unix(int64(s), 0) }
	for _, c := range []struct {
		name  string
		spans [][3]int // from, to, tokens
		want  float64
	}{
		{"one round", [][3]int{{0, 10, 100}, {0, 10, 100}}, 20},
		{"two rounds, a slow end", [][3]int{{0, 10, 100}, {0, 10, 100}, {10, 20, 100}, {10, 40, 300}}, 20},
		{"nothing", nil, 0},
	} {
		if got := pipeline.Pace(at, c.spans); got != c.want {
			t.Errorf("%s: %v tokens a second, want %v", c.name, got, c.want)
		}
	}
}

// TestOwnServerConfig: what a server of our own may be told.
func TestOwnServerConfig(t *testing.T) {
	for _, c := range []struct {
		name string
		edit func(*config.Analysis)
		want string
	}{
		{"short answers from our own server", func(a *config.Analysis) { a.Answers.SkipEmpty = true }, ""},
		{"short answers elsewhere", func(a *config.Analysis) {
			a.Answers.SkipEmpty = true
			p := a.Providers["textserver"]
			p.Server = ""
			a.Providers["textserver"] = p
		}, "skip_empty"},
		{"another server", func(a *config.Analysis) {
			p := a.Providers["textserver"]
			p.Server = "other"
			a.Providers["textserver"] = p
		}, "server"},
		{"less than none at once", func(a *config.Analysis) {
			p := a.Providers["textserver"]
			p.Concurrent = -1
			a.Providers["textserver"] = p
		}, "concurrent"},
	} {
		full, err := config.Load("")
		if err != nil {
			t.Fatal(err)
		}
		r := full.Analysis.Routes[core.RouteComment]
		r.Provider, r.Model = "textserver", "open-model"
		full.Analysis.Routes[core.RouteComment] = r
		c.edit(&full.Analysis)
		err = full.Analysis.Validate()
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}
