package store

import (
	"context"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// A new entity of the model's that is known already becomes a spelling of
// that one, and never a second entity of the same name.
func TestDecideKnown(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	if _, err := s.ImportSeed(ctx, &entities.Seed{Entities: []entities.SeedEntity{
		{ID: "ministry-of-oil", Name: "Ministry of Oil", Type: "organization"},
		{ID: "basra", Name: "Basra", NameAR: "البصرة", Type: "place"},
		{ID: "old", Name: "Old", Type: "brand"}, {ID: "kept", Name: "Kept", NameAR: "الباقي", Type: "brand"},
	}}, "seed"); err != nil {
		t.Fatal(err)
	}
	if err := s.MergeEntity(ctx, "old", "kept"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		surface, typ, id, name, ar, by string
		into, status                   string
	}{
		// Another ID, the same English name: a company or an office of the
		// state is one sort.
		{"وزاره النفط العراقيه", "brand", "iraqi-oil-ministry", "Ministry of Oil", "وزارة النفط", "model", "ministry-of-oil", "merged"},
		// By the Arabic name it got with that.
		{"نفط العراق", "organization", "oil-iraq", "Iraq Oil", "وزارة النفط", "model", "ministry-of-oil", "merged"},
		// A club isn't the town.
		{"نادي البصرة", "organization", "basra", "Basra", "البصرة", "model", "basra-2", "accepted"},
		// The ID of one that was merged.
		{"قديم", "brand", "old", "Old Brand", "قديم", "model", "kept", "merged"},
		// Two names of one run are one entity.
		{"زين", "brand", "zain", "Zain Iraq", "زين العراق", "model", "zain", "accepted"},
		{"زين العراق للاتصالات", "brand", "zain", "Zain", "زين", "model", "zain", "merged"},
		// What a person decides is done as said.
		{"كيان", "brand", "kept", "Kept", "", "owner", "kept-2", "accepted"},
	} {
		if err := s.AddCandidates(ctx, []Candidate{{Surface: c.surface, Type: c.typ, ContentID: "c1"}}); err != nil {
			t.Fatal(err)
		}
		if err := s.DecideCandidate(ctx, textnorm.Normalize(c.surface), c.typ, EntityDecision{Action: "approve", ID: c.id, Name: c.name, NameAR: c.ar, By: c.by}); err != nil {
			t.Fatal(err)
		}
		var into, status string
		if err := s.DB.QueryRow(ctx, `SELECT resolved_entity_id, status FROM analysis.entity_candidates WHERE surface = $1`, c.surface).Scan(&into, &status); err != nil {
			t.Fatal(err)
		}
		if into != c.into || status != c.status {
			t.Errorf("%s: %s %s, want %s %s", c.surface, status, into, c.status, c.into)
		}
	}
	reg, err := s.LoadRegistry(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"Ministry of Oil": "ministry-of-oil", "وزارة النفط": "ministry-of-oil", "وزاره النفط العراقيه": "ministry-of-oil", "زين": "zain", "قديم": "kept"} {
		if got := reg.Link("", name); got != want {
			t.Errorf("%s links to %q, want %q", name, got, want)
		}
	}
	// It was known by its English name only. One that has an Arabic name
	// keeps it.
	if e, _ := reg.Get("ministry-of-oil"); e.NameAR != "وزارة النفط" {
		t.Errorf("the ministry's Arabic name: %q", e.NameAR)
	}
	if e, _ := reg.Get("kept"); e.NameAR != "الباقي" {
		t.Errorf("an Arabic name was replaced: %q", e.NameAR)
	}
}
