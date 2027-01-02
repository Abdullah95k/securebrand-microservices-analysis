package pipeline

import (
	"math"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
)

func TestPlacesOfNames(t *testing.T) {
	reg := entities.New([]entities.Entity{{ID: "a", Name: "Alpha"}, {ID: "b", Name: "Beta"}, {ID: "c", Name: "Gamma"}},
		[]entities.Alias{{Alias: "alpha", EntityID: "a"}, {Alias: "beta", EntityID: "b"}, {Alias: "gamma", EntityID: "c"}, {Alias: "shop", EntityID: "c", Ambiguous: true}}, map[string]string{"old": "b"})
	names := func(ids ...string) *core.Result {
		r := &core.Result{}
		for _, id := range ids {
			r.Entities = append(r.Entities, core.Entity{ID: id, Name: id})
		}
		return r
	}
	got := PlacesOfNames(reg, []NameReadings{
		// Beta stands in the text and is lost with the pictures, which bring
		// gamma. The merged name is beta, and one off the list isn't counted.
		{Request: 1, Text: "alpha and beta", Shown: "gamma", First: names("a", "old", ""), Again: names("a", "b"), Media: names("a", "c")},
		// An ambiguous word counts as standing there, but not as clear; beta
		// stands nowhere.
		{Request: 2, Text: "the shop", Shown: "alpha", First: names("c", "b"), Again: names("b"), Media: names("b", "c", "a", "a")},
		{Request: 3, Text: "beta", First: names(), Again: names("b"), Media: names("b")},
		{Request: 3, First: names(), Again: names(make([]string, 11)...), Media: names(make([]string, 12)...)},
	})
	want := NamePlaces{Texts: 4, First: 4, Again: 4, Media: 6, MediaFull: 1, Clear: 3, FirstClear: 2, AgainClear: 3, MediaClear: 2, Change: -0.5 / 3,
		AgainLost: NamesBeside{All: 1, Own: 1}, AgainNew: NamesBeside{All: 1, Own: 1},
		MediaLost: NamesBeside{All: 1, Own: 1}, MediaNew: NamesBeside{All: 3, Own: 1, Shown: 2}}
	if got.Margin <= 0 || math.IsInf(got.Margin, 0) {
		t.Errorf("margin %v", got.Margin)
	}
	got.Margin = 0
	if math.Abs(got.Change-want.Change) > 1e-9 {
		t.Errorf("change %v, want %v", got.Change, want.Change)
	}
	got.Change = want.Change
	if got != want {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	if none := PlacesOfNames(reg, nil); none != (NamePlaces{}) {
		t.Errorf("of nothing: %+v", none)
	}
}
