package entities

import (
	"strings"
	"testing"
)

func testReg() *Registry {
	return New([]Entity{
		{ID: "asiacell", Name: "Asiacell", NameAR: "آسياسيل", Type: "brand", Tracked: true},
		{ID: "zain-iraq", Name: "Zain Iraq", NameAR: "زين العراق", Type: "brand"},
		{ID: "baghdad", Name: "Baghdad", NameAR: "بغداد", Type: "place"},
	}, []Alias{
		{Alias: "آسيا سيل", EntityID: "asiacell"},
		{Alias: "asia cell", EntityID: "asiacell"},
		{Alias: "شركة زين", EntityID: "zain-iraq"},
		{Alias: "x", EntityID: "missing"}, // alias of an unknown entity: ignored
	}, map[string]string{"old-asia": "asiacell"})
}

func TestFind(t *testing.T) {
	r := testReg()
	cases := map[string][]string{
		"شبكة اسياسيل خايسة":            {"asiacell"},
		"والاسياسيل كذلك":               {"asiacell"}, // clitics و + ال
		"بآسيا سيل ماكو نت":             {"asiacell"}, // clitic on a two-word alias
		"ASIA  CELL is down in Baghdad": {"asiacell", "baghdad"},
		"زين العراق وشركة زين":          {"zain-iraq"},
		"زين والله":                     nil, // "زين" alone is a word, not the brand
		"asiacellx":                     nil, // whole words only
		"":                              nil,
	}
	for text, want := range cases {
		got := r.Find(text)
		if len(got) != len(want) {
			t.Errorf("Find(%q) = %+v, want %v", text, got, want)
			continue
		}
		for i := range want {
			if got[i].EntityID != want[i] {
				t.Errorf("Find(%q)[%d] = %s, want %s", text, i, got[i].EntityID, want[i])
			}
		}
	}
	if m := r.Find("اسياسيل"); !m[0].Tracked || m[0].Name != "Asiacell" {
		t.Fatalf("tracked flag/name: %+v", m)
	}
	var nilReg *Registry
	if nilReg.Find("اسياسيل") != nil || nilReg.Link("asiacell", "") != "" {
		t.Fatal("nil registry")
	}
}

func TestLinkAndMerges(t *testing.T) {
	r := testReg()
	for _, c := range []struct{ id, name, want string }{
		{"asiacell", "whatever", "asiacell"},
		{"old-asia", "", "asiacell"}, // merged id followed
		{"made-up", "آسيا سيل", "asiacell"},
		{"", "بزين العراق", "zain-iraq"}, // clitic on the first word
		{"", "Korek", ""},
		{"", "", ""},
	} {
		if got := r.Link(c.id, c.name); got != c.want {
			t.Errorf("Link(%q, %q) = %q, want %q", c.id, c.name, got, c.want)
		}
	}
	if e, ok := r.Get("old-asia"); !ok || e.ID != "asiacell" {
		t.Fatal("Get must follow merges")
	}
	loop := New(nil, nil, map[string]string{"a": "b", "b": "a"})
	if _, ok := loop.Get("a"); ok {
		t.Fatal("merge loop resolved")
	}
	if r.Len() != 3 {
		t.Fatal("len")
	}
}

func TestAmbiguousAliasDoesNotLink(t *testing.T) {
	r := New([]Entity{{ID: "a", Name: "A", Type: "brand"}, {ID: "b", Name: "B", Type: "brand"}},
		[]Alias{{Alias: "shared", EntityID: "a"}, {Alias: "shared", EntityID: "b"}}, nil)
	if got := r.Link("", "shared"); got != "" {
		t.Fatalf("ambiguous alias linked to %s", got)
	}
	if got := r.Find("shared"); len(got) != 2 {
		t.Fatalf("find should report both candidates: %+v", got)
	}
}

func TestLoadSeed(t *testing.T) {
	s, err := LoadSeed("")
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Entities) < 30 {
		t.Fatalf("seed has %d entities", len(s.Entities))
	}
	var ents []Entity
	var aliases []Alias
	for _, e := range s.Entities {
		ents = append(ents, Entity{ID: e.ID, Name: e.Name, NameAR: e.NameAR, Type: e.Type})
		for _, a := range e.Aliases {
			aliases = append(aliases, Alias{Alias: a, EntityID: e.ID})
		}
		for _, a := range e.Ambiguous {
			aliases = append(aliases, Alias{Alias: a, EntityID: e.ID, Ambiguous: true})
		}
	}
	r := New(ents, aliases, nil)
	if m := r.Find("زين"); len(m) != 0 {
		t.Fatalf("the seed must not alias the common word زين: %+v", m)
	}
	if m := r.Find("رصيدي بكورك خلص"); len(m) != 1 || m[0].EntityID != "korek" {
		t.Fatalf("korek: %+v", m)
	}
	// An app whose Arabic name is an everyday word: a hint only, and no
	// tagged person of that name stays readable. Its full name links.
	for text, id := range map[string]string{"بلي والله صحيح": "baly", "رمضان كريم": "careem"} {
		if m := r.Find(text); len(m) != 1 || m[0].EntityID != id || !m[0].Ambiguous {
			t.Errorf("Find(%q) = %+v, want an ambiguous %s", text, m, id)
		}
	}
	for _, n := range []string{"بلي", "كريم", "صلاح الدين", "ميسان"} {
		if r.Known(n) {
			t.Errorf("Known(%q): a person tagged with that name would be sent out", n)
		}
	}
	if r.Link("", "كريم") != "" || r.Link("", "بلي") != "" || r.Link("", "تطبيق كريم") != "careem" || r.Link("", "baly") != "baly" ||
		!r.Known("Careem") || r.Link("", "صلاح الدين") != "saladin" {
		t.Error("careem, baly or saladin links wrongly")
	}
}

func TestAmbiguousAliases(t *testing.T) {
	r := New([]Entity{
		{ID: "pos-iraq-pm", Name: "Prime Minister of Iraq", NameAR: "رئيس مجلس الوزراء", Type: "position", Tracked: true},
		{ID: "asiacell", Name: "Asiacell", Type: "brand", Tracked: true},
	}, []Alias{
		{Alias: "رئيس الوزراء العراقي", EntityID: "pos-iraq-pm"},
		{Alias: "رئيس الوزراء", EntityID: "pos-iraq-pm", Ambiguous: true},
		{Alias: "رئيس مجلس الوزراء", EntityID: "pos-iraq-pm", Ambiguous: true},
	}, nil)
	// A generic title: a hint marked ambiguous.
	m := r.Find("رئيس الوزراء البريطاني يزور بغداد")
	if len(m) != 1 || m[0].EntityID != "pos-iraq-pm" || !m[0].Ambiguous {
		t.Fatalf("generic title: %+v", m)
	}
	// The qualified form settles it, even next to the generic one.
	m = r.Find("رئيس الوزراء العراقي قال ... ورئيس الوزراء وعد")
	if len(m) != 1 || m[0].Ambiguous {
		t.Fatalf("qualified title: %+v", m)
	}
	// The Arabic name itself is generic here: no link by name alone.
	for _, n := range []string{"رئيس الوزراء", "رئيس مجلس الوزراء", "ورئيس الوزراء"} {
		if id := r.Link("", n); id != "" {
			t.Errorf("Link(%q) = %q, want no link", n, id)
		}
		if !r.Ambiguous(n) {
			t.Errorf("Ambiguous(%q) = false", n)
		}
	}
	// The model's id (chosen from the context) still links, and
	// unambiguous names link by name.
	if r.Link("pos-iraq-pm", "رئيس الوزراء") != "pos-iraq-pm" || r.Link("", "رئيس الوزراء العراقي") != "pos-iraq-pm" ||
		r.Link("", "Prime Minister of Iraq") != "pos-iraq-pm" || r.Ambiguous("Asiacell") || r.Ambiguous("unknown") {
		t.Fatal("unambiguous linking broken")
	}
}

// Known: a whole name that is an unambiguous alias of a public entity. A
// private person, a generic title, an unknown name or a longer name that
// only contains an alias are not.
func TestKnown(t *testing.T) {
	r := New([]Entity{
		{ID: "examplebrand", Name: "Example Brand", Type: "brand"},
		{ID: "someone", Name: "Private Person", Type: "person_private"},
		{ID: "pm", Name: "Prime Minister of Iraq", Type: "position"},
	}, []Alias{{Alias: "رئيس الوزراء", EntityID: "pm", Ambiguous: true}}, nil)
	for name, want := range map[string]bool{
		"Example Brand": true, "example brand": true, "Private Person": false, "رئيس الوزراء": false,
		"Sara Ahmed": false, "Ali Example Brand": false, "": false,
	} {
		if r.Known(name) != want {
			t.Errorf("Known(%q) = %v", name, !want)
		}
	}
	var none *Registry
	if none.Known("Example Brand") {
		t.Fatal("nil registry knows a name")
	}
}

// TestPortalSpellings: a spelling known only from the portal's brands links
// a name, but never takes an entity's own name, makes no generic name sure,
// tells of no tracked entity, and opens no tagged name.
func TestPortalSpellings(t *testing.T) {
	r := New([]Entity{
		{ID: "asiacell", Name: "Asiacell", Type: "brand", Tracked: true},
		{ID: "zain-iraq", Name: "Zain Iraq", Type: "brand", Tracked: true},
		{ID: "korek", Name: "Korek", Type: "brand"},
		{ID: "baghdad", Name: "Baghdad", Type: "place"},
	}, []Alias{
		{Alias: "zain", EntityID: "zain-iraq", Ambiguous: true},
		{Alias: "asia net", EntityID: "asiacell", Portal: true},
		{Alias: "korek", EntityID: "asiacell", Portal: true},    // korek's own name
		{Alias: "baghdad", EntityID: "zain-iraq", Portal: true}, // a place's
		{Alias: "zain", EntityID: "korek", Portal: true},        // generic already
		{Alias: "zain", EntityID: "zain-iraq", Portal: true},    // its own, generic
		{Alias: "z card", EntityID: "zain-iraq", Portal: true},
		{Alias: "one line", EntityID: "zain-iraq", Portal: true}, // two brands'
		{Alias: "one line", EntityID: "korek", Portal: true},
		{Alias: "gone", EntityID: "missing", Portal: true},
	}, nil)
	for name, want := range map[string]string{"Asia Net": "asiacell", "korek": "korek", "baghdad": "baghdad", "zain": "", "z card": "zain-iraq",
		"one line": "", "gone": ""} {
		if got := r.Link("", name); got != want {
			t.Errorf("Link(%q) = %q, want %q", name, got, want)
		}
	}
	for text, want := range map[string]Match{
		"asia net":          {EntityID: "asiacell", Name: "Asiacell"},
		"asia net asiacell": {EntityID: "asiacell", Name: "Asiacell", Tracked: true},
		"z card":            {EntityID: "zain-iraq", Name: "Zain Iraq"},
		// Its own generic name and a sure spelling of the portal's: it is
		// zain-iraq, but only the portal says so.
		"zain z card": {EntityID: "zain-iraq", Name: "Zain Iraq"},
	} {
		got := r.Find(text)
		if text == "zain z card" { // korek is offered for "zain" too
			if len(got) != 2 || got[0] != (Match{EntityID: "korek", Name: "Korek", Ambiguous: true}) {
				t.Errorf("Find(%q) = %+v", text, got)
				continue
			}
			got = got[1:]
		}
		if len(got) != 1 || got[0] != want {
			t.Errorf("Find(%q) = %+v, want %+v", text, got, want)
		}
	}
	if !r.Known("asiacell") || r.Known("asia net") {
		t.Error("a tagged person's name is opened by a spelling of the portal's")
	}
	if got := r.Similar("asiacel", 1, map[string]bool{"asiacell": true}); len(got) != 0 {
		t.Errorf("an entity to be left out is shown: %v", got)
	}
	// Alike wants half of the words.
	if got := r.Similar("asiacell of the far south", 1, nil); len(got) != 0 {
		t.Errorf("one word of five is similar: %v", got)
	}
	if a, b := r.Similar("asiacell far south", 1, nil), r.Alike("asiacell far south", 1, nil); len(a) != 1 || len(b) != 0 {
		t.Errorf("one word of three: similar %v, alike %v", a, b)
	}
	if got := r.Alike("asiacell south", 1, nil); len(got) != 1 {
		t.Errorf("one word of two isn't alike: %v", got)
	}
	// The ministry of the same thing comes first, not one with more of the
	// words that all of them have.
	var ents []Entity
	for _, of := range []string{"Electricity", "Health", "Education", "Oil", "Defence"} {
		ents = append(ents, Entity{ID: "ministry-" + strings.ToLower(of), Name: "Ministry of " + of, Type: "organization"})
	}
	r = New(ents, []Alias{{Alias: "Iraqi Ministry of Education", EntityID: "ministry-education"}, {Alias: "Iraqi Ministry of Health", EntityID: "ministry-health"},
		{Alias: "Iraqi Ministry of Electricity", EntityID: "ministry-electricity"}, {Alias: "Iraqi Ministry of Defence", EntityID: "ministry-defence"}}, nil)
	if got := r.Alike("Iraqi Ministry of Oil", 3, nil); len(got) == 0 || !strings.HasPrefix(got[0], "ministry-oil:") {
		t.Errorf("alike: %v", got)
	}
}

// TestInside: a name that stands only inside another entity's longer name; once
// by itself is enough to count.
func TestInside(t *testing.T) {
	r := New([]Entity{{ID: "baghdad", Name: "Baghdad", Type: "place"}, {ID: "uni", Name: "University of Baghdad", Type: "organization"}, {ID: "post", Name: "Baghdad Post", Type: "media_outlet"}},
		[]Alias{{Alias: "Baghdad", EntityID: "baghdad"}, {Alias: "University of Baghdad", EntityID: "uni"}, {Alias: "Baghdad Post", EntityID: "post", Ambiguous: true}}, nil)
	for text, want := range map[string][]string{
		"University of Baghdad opens":                {"baghdad"},
		"University of Baghdad opens in Baghdad":     nil,
		"Baghdad post":                               {"baghdad"}, // also inside a name that is unsure
		"Baghdad":                                    nil,
		"the University of Baghdad, Baghdad Post":    {"baghdad"},
		"nothing here":                               nil,
		"University of Baghdad University of Baghda": {"baghdad"},
	} {
		got := r.Inside(text)
		if len(got) != len(want) {
			t.Errorf("Inside(%q) = %v, want %v", text, got, want)
		}
		for _, id := range want {
			if !got[id] {
				t.Errorf("Inside(%q) = %v, want %v", text, got, want)
			}
		}
	}
	if got := (*Registry)(nil).Inside("Baghdad"); len(got) != 0 {
		t.Errorf("no registry: %v", got)
	}
}

// TestNamed: what stands in a text so clearly that nobody has to read it: a name
// of several words that one entity alone has, of a person, organisation, media
// outlet or brand, by itself and not the page's own.
func TestNamed(t *testing.T) {
	r := New([]Entity{
		{ID: "uni", Name: "University of Light", Type: "organization"},
		{ID: "press", Name: "University of Light Press", Type: "media_outlet"},
		{ID: "light", Name: "Light", Type: "brand"},
		{ID: "city", Name: "City of Light", Type: "place"},
		{ID: "sami", Name: "Sami Example", Type: "person_public"},
		{ID: "two", Name: "Two Names", Type: "brand"},
		{ID: "other", Name: "Other", Type: "brand"},
		{ID: "old", Name: "Old", Type: "brand"},
	}, []Alias{
		{Alias: "the big one", EntityID: "two", Ambiguous: true},
		{Alias: "portal line", EntityID: "other", Portal: true},
		{Alias: "شركة الضياء", EntityID: "light"},
		{Alias: "older name", EntityID: "old"},
	}, map[string]string{"old": "two"})
	for _, c := range []struct{ text, account, want string }{
		{"the University of Light and Sami Example", "", "sami uni"},
		{"Sami Example, Sami Example", "", "sami"},
		{"Light", "", ""},                          // one word
		{"City of Light", "", ""},                  // a place
		{"the big one", "", ""},                    // could be anything
		{"the big one, Two Names", "", "two"},      // settled by the other
		{"portal line", "", ""},                    // only a client calls it so
		{"older name", "", "two"},                  // merged since
		{"University of Light Press", "", "press"}, // not the university
		{"University of Light Press, University of Light", "", "press uni"},
		{"بشركة الضياء", "", "light"},
		{"University of Light and Sami Example", "University of Light", "sami"},
		{"Two Names", "The Big One", ""}, // the page's, by an unsure name
		{"nothing", "", ""},
		{"", "University of Light", ""},
	} {
		var got []string
		for _, e := range r.Named(c.text, c.account) {
			got = append(got, e.ID)
		}
		if g := strings.Join(got, " "); g != c.want {
			t.Errorf("Named(%q, %q) = %q, want %q", c.text, c.account, g, c.want)
		}
	}
	if got := (*Registry)(nil).Named("Sami Example", ""); got != nil {
		t.Errorf("no registry: %v", got)
	}
}
