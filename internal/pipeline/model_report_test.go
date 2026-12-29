package pipeline

import (
	"slices"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

func TestGiven(t *testing.T) {
	name := func(id, n string) core.Entity { return core.Entity{ID: id, Name: n, Type: "organization"} }
	pairs := []TrialPair{
		{Today: &core.Result{Topics: []string{"services.power", "services.water"}, Entities: []core.Entity{name("e1", "One"), name("", "Two")}},
			Other: &core.Result{Topics: []string{"services.power", "politics.parliament", "politics.parliament"}, Entities: []core.Entity{name("e1", "One")}}},
		// Nothing given is nothing, not one empty topic.
		{Today: &core.Result{}, Other: &core.Result{Topics: []string{"other"}}},
		{Today: &core.Result{}, Other: &core.Result{}},
	}
	want := []Finding{
		{Name: "topics", Today: 2, Both: 1, Only: 2},
		{Name: "topics' areas", Today: 1, Both: 1, Only: 2},
		{Name: "names", Today: 2, Both: 1},
		{Name: "names on our list", Today: 1, Both: 1},
	}
	if got := Given(pairs); !slices.Equal(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}
