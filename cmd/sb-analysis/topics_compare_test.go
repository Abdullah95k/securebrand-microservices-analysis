package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/fake"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/registry"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
)

// TestTopicsCompare: the comparison prints counts and costs, never a text or
// a name, and starts only when the money is there.
func TestTopicsCompare(t *testing.T) {
	db := testenv.Postgres(t)
	ctx := context.Background()
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	full, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg := full.Analysis
	for name, r := range cfg.Routes {
		r.Provider, r.FallbackProvider, r.Model = "primary", "", "fake"
		cfg.Routes[name] = r
	}
	cfg.Pricing["fake"] = config.ModelPrice{Input: 10, Output: 10, CacheRead: 1}
	tax, err := taxonomy.Load("")
	if err != nil {
		t.Fatal(err)
	}
	st := store.New(db, time.UTC)
	reg, _ := registry.New(nil)
	reg.Add("primary", fake.New("primary"), true, 0)
	p := pipeline.New(st, reg, tax, cfg, nil)
	at := time.Now().Add(-3 * time.Hour)
	var items []*core.Item
	for i := range 6 {
		it := &core.Item{ContentID: fmt.Sprintf("fb:comment:%d", i), Platform: "facebook", Kind: core.KindComment, SourceID: "fb:page:1", ThreadID: fmt.Sprintf("fb:post:%d", i%2),
			ParentID: fmt.Sprintf("fb:post:%d", i%2), AuthorKey: []byte{byte(i)}, CreatedAt: at, ObservedAt: at, Text: fmt.Sprintf("الكهرباء مقطوعة %d", i), Status: core.StatusVisible, Version: 1}
		if i >= 4 { // long posts
			it.Kind, it.ContentID, it.ParentID = core.KindPost, it.ThreadID, ""
			it.Text = strings.Repeat("خبر طويل عن الكهرباء في بغداد وعن شبكتنا. ", 40)
			it.SourceID, it.SourceName = fmt.Sprintf("fb:page:%d", i), []string{"Asiacell Iraq", "أخبار بغداد"}[i-4]
		}
		items = append(items, it)
	}
	if _, err := st.Ingest(ctx, items, p.Plan); err != nil {
		t.Fatal(err)
	}
	if err := p.SubmitBatches(ctx); err != nil {
		t.Fatal(err)
	}
	if err := p.PollBatches(ctx); err != nil {
		t.Fatal(err)
	}

	c := topicsCompare{comments: 100, posts: 10, perPost: 20, days: 3, seed: 1, maxUSD: 5}
	var b strings.Builder
	if err := c.run(ctx, p, &b); err != nil {
		t.Fatal(err)
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	for _, want := range []string{"comments (and short posts): 4 texts, each read 4 times", "long posts: 2 texts, each read 4 times",
		"all 2 0 4 4 0 0 0", `how often "none" differs from "all", beside two readings with "all"`, "mood 4 0.0% 0.0% +0.0 ± 0.0 within the noise",
		"mood 2 0.0% 0.0% +0.0 ± +Inf too few requests to tell"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	for _, no := range []string{"الكهرباء", "fb:", "ABOVE"} {
		if strings.Contains(out, no) {
			t.Errorf("%q is in:\n%s", no, b.String())
		}
	}
	// --pages: the two long posts share a request; the second is of another
	// page, and only it is compared.
	p.SetEntities(entities.New([]entities.Entity{{ID: "asiacell", Name: "Asiacell", Type: "brand"}}, []entities.Alias{{Alias: "Asiacell", EntityID: "asiacell"}}, nil))
	c.pages = true
	b.Reset()
	if err := c.run(ctx, p, &b); err != nil {
		t.Fatal(err)
	}
	out = strings.Join(strings.Fields(b.String()), " ")
	for _, want := range []string{"long posts: 2 texts, each read 3 times 1 of them are of another page than their request's first",
		"reading 1 (all): 0 of 1 name a brand", "reading 3 (first page for all): 1 of 1 name a brand",
		`how often "first page for all" differs from "all"`} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	for _, no := range []string{"comments (and", "Asiacell", "asiacell", "fb:"} {
		if strings.Contains(out, no) {
			t.Errorf("%q is in:\n%s", no, b.String())
		}
	}
	c.pages = false
	// --cheaper: the three ways that cost less, each alone and together.
	c.cheaper, c.pack = true, 20
	b.Reset()
	if err := c.run(ctx, p, &b); err != nil {
		t.Fatal(err)
	}
	out = strings.Join(strings.Fields(b.String()), " ")
	for _, want := range []string{"topics keep their Arabic name", "comments (and short posts): 4 texts, each read 6 times", "long posts: 2 texts, each read 5 times",
		"packed 1 0 4", "all three 1 0 4", "flags 4 0.0% 0.0%", "negative 0 0 0", "packed: DOESN'T PASS: topics (too few requests to tell)"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	for _, no := range []string{"الكهرباء", "Asiacell", "asiacell", "fb:"} {
		if strings.Contains(out, no) {
			t.Errorf("%q is in:\n%s", no, b.String())
		}
	}
	c.pages = true
	if err := c.run(ctx, p, &b); err == nil {
		t.Error("two questions at once")
	}
	c.pages, c.cheaper = false, false
	c.maxUSD = 0.0001
	if err := c.run(ctx, p, &b); err == nil || !strings.Contains(err.Error(), "above --max-usd") {
		t.Errorf("above its limit: %v", err)
	}
	c.maxUSD, p.Budget.DailyUSD = 5, 0.0001
	if err := c.run(ctx, p, &b); err == nil || !strings.Contains(err.Error(), "today's budget") {
		t.Errorf("without money today: %v", err)
	}
}
