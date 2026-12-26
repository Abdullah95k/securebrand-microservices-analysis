package curate

import (
	"context"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/registry"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
)

// TestApprovedBefore: a topic that was approved before this database began
// joins the list again once enough items propose it, without the model; any
// other waits for the model.
func TestApprovedBefore(t *testing.T) {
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
	if _, _, err := st.RestoreTopics(ctx, []taxonomy.Decided{
		{ID: "economy.rare", Parent: "economy", EN: "Rare coins", Status: taxonomy.Active},
		{ID: "economy.farms", Parent: "economy", EN: "Farms", Status: taxonomy.Active},
		{ID: "economy.farms.dates", Parent: "economy.farms", EN: "Date palms", Status: taxonomy.Active}}, nil, 20, 5); err != nil {
		t.Fatal(err)
	}
	c := &Curator{Store: st, Providers: &registry.Registry{}, Taxonomy: func() *taxonomy.Taxonomy { return tax },
		Cfg: config.AnalysisTopics{ApproveMinItems: 5, Curation: config.Route{Provider: "anthropic", Model: "m"}}}
	propose := func(en string, times int) {
		t.Helper()
		for range times {
			if _, err := st.ResolveTopics(ctx, [][]core.TopicProposal{{{EN: en, Parent: "economy"}}}, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	status := func(id string) (s string) {
		t.Helper()
		if err := db.QueryRow(ctx, `SELECT status FROM analysis.topics WHERE topic_id = $1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	propose("New shops", 9)
	propose("rare coins", 4)
	if v, err := c.Run(ctx); err != nil || v != "" || status("economy.rare") != taxonomy.Candidate {
		t.Errorf("after 4 proposals: version %q, %s, %v", v, status("economy.rare"), err)
	}
	propose("rare coins", 1)
	if v, err := c.Run(ctx); err != nil || v == "" || status("economy.rare") != taxonomy.Active || status("economy.new_shops") != taxonomy.Candidate {
		t.Errorf("after 5 proposals: version %q, %s and %s, %v", v, status("economy.rare"), status("economy.new_shops"), err)
	}
	// A sub-topic brings the topic above it along: alone it has no place.
	propose("date palms", 5)
	if _, err := c.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if list, err := st.LoadTaxonomy(ctx); err != nil || !list.Valid("economy.farms.dates") || !list.Valid("economy.farms") {
		t.Errorf("the sub-topic isn't on the list: %v", err)
	}
}
