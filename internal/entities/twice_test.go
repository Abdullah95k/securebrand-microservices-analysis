package entities

import (
	"slices"
	"testing"
	"time"
)

// TestLearnPast: a past reading keeps only the registry's name of what it
// linked; the words of the texts come from the readings made since.
func TestLearnPast(t *testing.T) {
	reg := New([]Entity{
		{ID: "asiacell", Name: "Asiacell", Type: "brand"},
		{ID: "najaf-fc", Name: "Najaf FC", Type: "organization"},
		{ID: "popular-mobilization", Name: "Popular Mobilization Forces", Type: "organization"},
		{ID: "baghdad", Name: "Baghdad", Type: "place"},
	}, nil, nil)
	begin := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	past := []PastEntity{
		{ID: "asiacell", Type: "brand", First: begin, Spellings: []PastSpelling{{Text: "Asiacell", Linked: 90, All: 90}}},
		{ID: "korek-telecom", Type: "brand", First: begin.Add(48 * time.Hour), Spellings: []PastSpelling{{Text: "Korek Telecom", Linked: 90, All: 90}}},
		{ID: "al-najaf-sc", Type: "organization", First: begin, Spellings: []PastSpelling{{Text: "Al-Najaf SC", Linked: 50, All: 50}}},
		{ID: "hashd-al-shaabi", Type: "organization", First: begin, Spellings: []PastSpelling{{Text: "Hashd al-Shaabi", Linked: 50, All: 50}}},
		{ID: "prime-minister-of-iraq", Type: "position", First: begin, Spellings: []PastSpelling{{Text: "Prime Minister of Iraq", Linked: 50, All: 50}}},
		{ID: "donald-trump", Type: "person_public", First: begin, Spellings: []PastSpelling{{Text: "Donald Trump", Linked: 50, All: 50}}},
		{ID: "zain-iraq", Type: "brand", First: begin, Spellings: []PastSpelling{{Text: "Zain Iraq", Linked: 50, All: 50}}},
		{ID: "melania-trump", Type: "person_public", First: begin, Spellings: []PastSpelling{{Text: "Melania Trump", Linked: 50, All: 50}}},
	}
	id := func(id, name, typ string) Named { return Named{ID: id, Name: name, Type: typ} }
	word := func(name, typ string) Named { return Named{Name: name, Type: typ} }
	var pairs []Twice
	add := func(times, hours int, past, now []Named) {
		for range times {
			pairs = append(pairs, Twice{At: begin.Add(time.Duration(hours) * time.Hour), Past: past, Now: now})
		}
	}
	korek, asia := id("korek-telecom", "Korek Telecom", "brand"), id("asiacell", "Asiacell", "brand")
	// Alone in its place, also as another sort of company; the second word
	// is found once the first is known, beside it or beside another brand.
	add(10, 60, []Named{korek}, []Named{word("كورك", "brand")})
	add(2, 60, []Named{korek}, []Named{word("كورك", "organization")})
	add(4, 60, []Named{korek, asia}, []Named{word("كورك", "brand"), word("اسيا سيل", "brand")})
	// Before it had an ID the past had the word itself: that says nothing
	// against it.
	add(5, 1, []Named{word("كورك", "brand")}, []Named{word("كورك", "brand")})
	// The very name, without an ID; the same ID.
	add(3, 60, []Named{korek}, []Named{word("Korek Telecom", "brand")})
	add(6, 60, []Named{asia}, []Named{asia})
	// Another ID: one with a name like it, one without.
	add(5, 60, []Named{id("al-najaf-sc", "Al-Najaf SC", "organization")}, []Named{id("najaf-fc", "Najaf FC", "organization")})
	add(5, 60, []Named{id("hashd-al-shaabi", "Hashd al-Shaabi", "organization")}, []Named{id("popular-mobilization", "Popular Mobilization Forces", "organization")})
	// A general word: often the past left it without an ID.
	add(6, 60, []Named{id("prime-minister-of-iraq", "Prime Minister of Iraq", "position")}, []Named{word("رئيس الوزراء", "position")})
	add(6, 60, []Named{word("رئيس الوزراء", "position")}, []Named{word("رئيس الوزراء", "position")})
	// Two named together: only one of them was ever alone.
	trump, melania := id("donald-trump", "Donald Trump", "person_public"), id("melania-trump", "Melania Trump", "person_public")
	add(9, 60, []Named{trump}, []Named{word("ترامب", "person_public")})
	add(4, 60, []Named{trump, melania}, []Named{word("ترامب", "person_public"), word("ميلانيا", "person_public")})
	// Named by one of the two readings only.
	add(3, 60, []Named{trump}, []Named{id("baghdad", "Baghdad", "place")})
	add(2, 60, nil, []Named{word("كورك", "brand")})
	add(1, 60, []Named{trump}, []Named{word("بايدن", "person_public")})

	// A name that is also an everyday word, and one that is hardly ever
	// anything else.
	add(4, 60, []Named{id("zain-iraq", "Zain Iraq", "brand")}, []Named{word("زين", "brand")})
	for i := range pairs[len(pairs)-4:] {
		pairs[len(pairs)-4+i].Text = "شبكة زين"
	}
	for range 6 {
		pairs = append(pairs, Twice{At: begin, Text: "والله زين اليوم"})
	}
	for i := range 3 {
		pairs[i].Text = "شبكة وكورك"
	}
	add(1, 60, []Named{asia}, []Named{word("آسيا", "brand")})

	got, c := LearnPast(reg, past, pairs)
	byID := map[string]PastEntity{}
	for _, p := range got {
		byID[p.ID] = p
	}
	for id, want := range map[string]PastSpelling{
		"korek-telecom": {Text: "كورك", Linked: 12, All: 12, texts: 3, meant: 3},
		"zain-iraq":     {Text: "زين", Linked: 4, All: 4, texts: 10, meant: 4}, "asiacell": {Text: "اسيا سيل", Linked: 4, All: 4},
		"prime-minister-of-iraq": {Text: "رئيس الوزراء", Linked: 6, All: 12},
		"donald-trump":           {Text: "ترامب", Linked: 9, All: 9}, "melania-trump": {Text: "ميلانيا", Linked: 4, All: 4},
	} {
		want.learned = true
		if sp := byID[id].Spellings; len(sp) != 2 || sp[1] != want {
			t.Errorf("%s: %+v, want %+v", id, sp, want)
		}
	}
	if p := byID["al-najaf-sc"]; p.Today != "najaf-fc" || len(p.Unlike) != 0 {
		t.Errorf("%+v", p)
	}
	if p := byID["hashd-al-shaabi"]; p.Today != "" || !slices.Equal(p.Unlike, []string{"popular-mobilization"}) {
		t.Errorf("%+v", p)
	}
	if len(past[1].Spellings) != 1 {
		t.Error("the entities given were changed")
	}
	want := Compared{Texts: len(pairs), IDs: 10 + 2 + 8 + 3 + 6 + 5 + 5 + 6 + 9 + 8 + 3 + 1 + 4 + 1, Same: 6, OtherID: 10, Spelling: 10 + 2 + 8 + 3 + 9 + 8 + 4,
		Perhaps: 6 + 1 + 1, NotNamed: 3, Now: 10 + 2 + 8 + 5 + 3 + 6 + 5 + 5 + 6 + 6 + 9 + 8 + 3 + 2 + 1 + 4 + 1, NowNew: 3 + 2, NowNewID: 3, NowPerhaps: 6 + 1 + 1,
		Unlike: 1, Sure: 4, Hints: 2, Once: 2, Everyday: 1}
	if c != want {
		t.Errorf("%+v\nwant %+v", c, want)
	}

	// The plan: the club under the ID more readings carry, the others with
	// the words of the texts.
	steps := map[string]PastStep{}
	for _, s := range PlanPast(reg, got, PastSince{Refused: func(string, string) bool { return false }, Keep: func(string) bool { return false }, Named: func(string) int { return 0 }}) {
		steps[s.Past.ID] = s
	}
	if s := steps["korek-telecom"]; s.Fate != PastNew || s.Name != "Korek Telecom" || s.NameAR != "كورك" {
		t.Errorf("%+v", s)
	}
	if s := steps["al-najaf-sc"]; s.Fate != PastBack || s.From != "najaf-fc" {
		t.Errorf("%+v", s)
	}
	if s := steps["prime-minister-of-iraq"]; s.Fate != PastNew || s.NameAR != "" || !slices.Equal(s.Hints, []string{"رئيس الوزراء"}) {
		t.Errorf("%+v", s)
	}
	if s := steps["asiacell"]; s.Fate != PastSame || !slices.Equal(s.Sure, []string{"اسيا سيل"}) {
		t.Errorf("%+v", s)
	}
}
