package main

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
)

// TestPastTopics: the topics are counted first, with what the longer list
// costs, and brought back only when told to; none is named.
func TestPastTopics(t *testing.T) {
	db := testenv.Postgres(t)
	ctx := context.Background()
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	st := store.New(db, time.UTC)
	tax, err := taxonomy.Load("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ImportTaxonomy(ctx, tax, "seed"); err != nil {
		t.Fatal(err)
	}
	var rs []store.PastReading
	for i := range 30 {
		topics := []string{"economy", "economy.camels"}
		if i < 3 {
			topics = []string{"economy.rare"}
		}
		rs = append(rs, store.PastReading{ContentID: fmt.Sprintf("fb:comment:%d", i), InputHash: bytes.Repeat([]byte{7}, 32), Version: 1, Route: core.RouteComment,
			Prov: core.Provenance{Model: "haiku", AnalyzedAt: time.Now()}, Result: core.Result{Topics: topics}})
	}
	if _, err := st.SavePast(ctx, rs); err != nil {
		t.Fatal(err)
	}
	c := &pastTopics{store: st, least: 20, daily: 18, then: []taxonomy.Decided{
		{ID: "economy.camels", Parent: "economy", EN: "Camels", Status: taxonomy.Active},
		{ID: "economy.rare", Parent: "economy", EN: "Rare coins", Status: taxonomy.Active},
		{ID: "economy.dromedary", Parent: "economy", EN: "Dromedary", Status: taxonomy.Merged, Into: "economy.camels"},
		{ID: "other.fluff", Parent: "other", EN: "Fluff", Status: taxonomy.Rejected}}}
	c.cfg.Topics.ApproveMinItems = 5
	c.cfg.Routes = map[string]config.Route{core.RouteComment: {Model: "haiku"}}
	c.cfg.Pricing = map[string]config.ModelPrice{"haiku": {Input: 1, Output: 5, CacheRead: 0.1, BatchDiscount: 0.5}}
	run := func(apply bool) string {
		t.Helper()
		var b strings.Builder
		c.apply = apply
		if err := c.run(ctx, &b); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	check := func(out string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(strings.Join(strings.Fields(out), " "), strings.Join(strings.Fields(w), " ")) {
				t.Errorf("no %q in:\n%s", w, out)
			}
		}
		for _, name := range []string{"camels", "Camels", "rare", "Rare", "luff", "romedary"} {
			if strings.Contains(out, name) {
				t.Errorf("%q is named in:\n%s", name, out)
			}
		}
	}
	n := tax.Len()
	check(run(false), fmt.Sprintf("today: %d on the list, 0 only proposed", n), "approved: 2, carried 30 times", "2 topics, 30 times: comes back",
		"merged into another: 1, carried 0 times", "rejected: 1, carried 0 times", fmt.Sprintf("1 2 100.0%% 0 %d", n+2), fmt.Sprintf("20 1 90.0%% 1 %d", n+1), "approve_min_items is 5", "? ? <- --min-readings", "nothing changed")

	// A day's requests: 10 in batches that read the prompt from the cache.
	for range 10 {
		id := uuid.New()
		if err := st.StartRequest(ctx, store.RequestRow{ID: id, Route: core.RouteComment, Lane: core.LaneBatch, Provider: "anthropic", Model: "haiku",
			ContentIDs: []string{"fb:comment:1"}, InputHashes: [][]byte{{1}}}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.WriteResults(ctx, nil, store.RequestOutcome{ID: id, Provider: "anthropic", Model: "haiku", Usage: [4]int{1000, 1000, 15000, 0}, CostUSD: 0.00375}); err != nil {
			t.Fatal(err)
		}
	}
	old, err := c.sizes(listedToday(t, st))
	if err != nil {
		t.Fatal(err)
	}
	longer, err := c.sizes(append(listedToday(t, st), c.then[0]))
	if err != nil {
		t.Fatal(err)
	}
	// 15,000 tokens a request were read from the cache; the longer list
	// needs more in the same measure.
	ratio := float64(longer[core.RouteComment]-old[core.RouteComment]) / float64(old[core.RouteComment])
	extra := ratio * 15000 * 0.1 / 1e6 * 0.5
	out := run(false)
	check(out, fmt.Sprintf("20 1 90.0%% 1 %d %.0f %.1f%% $%.2f <- --min-readings", n+1, ratio*15000, 100*extra/0.00375, 18*extra/(0.00375+extra)))

	check(run(true), fmt.Sprintf("done: the list is version %s.1, with %d topics", tax.Version, n+1))
	check(run(true), "1 topics, 27 times: the same today: nothing to do", "nothing to bring back")
}

func listedToday(t *testing.T, st *store.Store) []taxonomy.Decided {
	t.Helper()
	p, err := st.PlanTopics(context.Background(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return p.After(nil)
}
