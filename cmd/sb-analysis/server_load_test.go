package main

import (
	"context"
	"strings"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/fake"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/registry"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
)

// TestServerLoadPrints: a line for each number of requests at once, and no text.
// It needs no database, so nothing can be stored.
func TestServerLoadPrints(t *testing.T) {
	full, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	tax, err := taxonomy.Load("")
	if err != nil {
		t.Fatal(err)
	}
	reg, _ := registry.New(nil)
	reg.Add("textserver", fake.New("textserver"), false, 0)
	reg.Add("anthropic", fake.New("anthropic"), true, 0)
	c := serverLoad{levels: "2, 4", rounds: 2, need: 1000,
		load: pipeline.ServerLoad{P: pipeline.New(nil, reg, tax, full.Analysis, nil), Provider: "textserver", Model: "open-model", Comments: 5, Seed: 1}}
	var b strings.Builder
	if err := c.run(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	for _, want := range []string{"open-model at textserver: made-up comments, 5 in a request", "at once requests failed tokens/s", " 2 4 0 ", " 4 8 0 ", " 0.0% ",
		"A request may take 10m0s (analysis.providers.textserver.timeout)."} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	for _, r := range b.String() {
		if r > 0x600 && r < 0x6ff {
			t.Fatalf("a comment is in:\n%s", b.String())
		}
	}
	for name, edit := range map[string]func(*serverLoad){
		"no number":          func(c *serverLoad) { c.levels = "4,many" },
		"no rounds":          func(c *serverLoad) { c.rounds = 0 },
		"no model":           func(c *serverLoad) { c.load.Model = "" },
		"somebody else's":    func(c *serverLoad) { c.load.Provider = "anthropic" },
		"too long a request": func(c *serverLoad) { c.load.Comments = 41 },
	} {
		bad := c
		edit(&bad)
		if err := bad.run(context.Background(), &b); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
