package pipeline

import (
	"math"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
)

func TestPlacesOfNames(t *testing.T) {
	reg := entities.New([]entities.Entity{{ID: "a", Name: "Alpha"}, {ID: "b", Name: "Beta", Tracked: true}, {ID: "c", Name: "Gamma"}},
		[]entities.Alias{{Alias: "alpha", EntityID: "a"}, {Alias: "beta", EntityID: "b"}, {Alias: "gamma", EntityID: "c"}, {Alias: "shop", EntityID: "c", Ambiguous: true}}, map[string]string{"old": "b"})
	names := func(ids ...string) *core.Result {
		r := &core.Result{}
		for _, id := range ids {
			r.Entities = append(r.Entities, core.Entity{ID: id, Name: id})
		}
		return r
	}
	got := PlacesOfNames(reg, nil, []NameReadings{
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
		Silent: 1, Sure: 2, SureGone: 1,
		Followed: 2, FirstFollowed: 1, AgainFollowed: 2, MediaFollowed: 1,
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
	// A way that is asked about each name says "no" or nothing. Alpha, which
	// both others give, gets a no; beta, which one gives, no line.
	no := names("c")
	no.NotAbout = []string{"a", "gone"}
	got = PlacesOfNames(reg, nil, []NameReadings{
		{Request: 1, Text: "alpha, beta and gamma", First: names("a", "b", "c"), Again: names("a", "c"), Media: no},
		// Given after all: that counts.
		{Request: 2, Text: "alpha", First: names("a"), Again: names("a"), Media: &core.Result{Entities: names("a").Entities, NotAbout: []string{"a"}}},
		{Request: 3, Text: "beta", First: names("b"), Again: names("b"), Media: names()},
	})
	if got.Clear != 5 || got.MediaClear != 2 || got.No != 1 || got.Silent != 2 || got.Sure != 4 || got.SureNo != 1 || got.SureGone != 1 {
		t.Errorf("asked about each: %+v", got)
	}
	if none := PlacesOfNames(reg, nil, nil); none != (NamePlaces{}) {
		t.Errorf("of nothing: %+v", none)
	}
}

// A post's names stand apart from those that only its pictures show. Without
// pictures the list is what it was.
func TestPostHints(t *testing.T) {
	reg := entities.New([]entities.Entity{{ID: "a", Name: "Alpha"}, {ID: "b", Name: "Beta"}, {ID: "c", Name: "Gamma"}},
		[]entities.Alias{{Alias: "alpha", EntityID: "a"}, {Alias: "beta", EntityID: "b"}, {Alias: "gamma", EntityID: "c"}, {Alias: "shop", EntityID: "c", Ambiguous: true}}, nil)
	ids := func(hs []prompt.Hint) (s string) {
		for _, h := range hs {
			if s += h.ID; h.Ambiguous {
				s += "?"
			}
		}
		return s
	}
	for name, c := range map[string]struct{ text, desc, speech, own, shown string }{
		"no pictures":                            {"beta at the shop", "", "", "bc?", ""},
		"a name of the text that is shown, too":  {"beta", "alpha and beta", "", "b", "a"},
		"only shown, and not surely":             {"beta", "a shop", "", "b", "c?"},
		"the picture says who the text may mean": {"the shop", "gamma", "", "c?", "c"},
		"no surer in the picture":                {"the shop", "a shop", "", "c?", ""},
		"said":                                   {"hello", "a man", "alpha", "", "a"},
	} {
		var shows []prompt.Shown
		if c.desc != "" {
			shows = []prompt.Shown{{Kind: prompt.ShownVideo, Desc: c.desc, Speech: c.speech}}
		}
		if own, shown := postHints(reg, c.text, shows); ids(own) != c.own || ids(shown) != c.shown {
			t.Errorf("%s: %s and %s, want %s and %s", name, ids(own), ids(shown), c.own, c.shown)
		}
	}
}

// A name counts as followed when the list marks it, or when the portal's
// names have it as a whole. Without the portal's names only the mark counts.
func TestFollowedWithoutPortal(t *testing.T) {
	reg := entities.New([]entities.Entity{{ID: "a", Name: "Alpha"}, {ID: "b", Name: "Beta", Tracked: true}}, nil, nil)
	for id, want := range map[string]bool{"a": false, "b": true, "gone": false} {
		if Followed(reg, nil, id, []string{"alpha"}) != want {
			t.Errorf("%s: %v", id, !want)
		}
	}
}
