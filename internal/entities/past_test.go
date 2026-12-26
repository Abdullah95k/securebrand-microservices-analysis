package entities

import (
	"slices"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// TestPlanPast: what becomes of November's entities on today's list.
func TestPlanPast(t *testing.T) {
	first := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)
	reg := New([]Entity{
		{ID: "asiacell", Name: "Asiacell", NameAR: "اسياسيل", Type: "brand"},
		{ID: "basra-oil-co", Name: "Basra Oil Co", NameAR: "شركة نفط البصرة", Type: "organization"},
		{ID: "najaf", Name: "Najaf", NameAR: "النجف", Type: "place"},
		{ID: "kept", Name: "Kept", Type: "brand"},
		{ID: "tigris", Name: "Tigris", NameAR: "نهر دجلة", Type: "place"},
		{ID: "oil-ministry", Name: "Oil Ministry", NameAR: "وزارة النفط", Type: "organization"},
		{ID: "undone", Name: "Undone", Type: "person_public"},
		{ID: "undone-kept", Name: "Undone Kept", Type: "person_public"},
		{ID: "undone-ours", Name: "Undone Ours", Type: "person_public"},
	}, []Alias{{Alias: "كريم", EntityID: "kept", Ambiguous: true}}, map[string]string{"asia": "asiacell"})
	name := func(text string, linked, all int) PastSpelling {
		return PastSpelling{Text: text, Linked: linked, All: all}
	}
	past := func(id, typ string, sp ...PastSpelling) PastEntity {
		n := 0
		for _, s := range sp {
			n += s.Linked
		}
		return PastEntity{ID: id, Type: typ, Mentions: n, First: first, Spellings: sp}
	}
	steps := PlanPast(reg, []PastEntity{
		// The same ID, also through a merge since: only its spellings count.
		past("asiacell", "brand", name("اسياسيل", 900, 900), name("آسيا سيل", 40, 41), name("واسياسيل", 9, 9), name("الشركة", 5, 900), name("الشبكة", 30, 100), name("زاكو", 1, 1)),
		past("asia", "brand", name("asia cell", 12, 12)),
		// Known today by another ID, called another sort of company then.
		past("basra-oil-company", "brand", name("شركة نفط البصرة", 80, 80), name("نفط البصرة", 20, 21)),
		// Known today by an ID nobody decided: the past one stays.
		past("ministry-of-oil", "organization", name("وزارة النفط", 60, 60), name("النفط العراقية", 8, 8), name("oil ministry", 3, 3)),
		past("iraqi-oil-ministry", "organization", name("وزارة النفط", 7, 7)),
		// So does today's, when more readings carry it.
		past("tigris-river", "place", name("نهر دجلة", 40, 40)),
		// A club isn't the town, and leaves the town its name.
		past("al-najaf-sc", "organization", name("النجف", 50, 52), name("نادي النجف", 30, 30)),
		// New; "كريم" is somebody's hint already.
		past("korek", "brand", name("كورك", 70, 70), name("Korek Telecom", 10, 10), name("korek", 4, 4), name("كريم", 6, 6)),
		// Its Arabic name went to the more often named one before it.
		past("korek-2", "brand", name("كورك", 3, 3)),
		past("somebody", "person_private", name("فلان", 9, 9)),
		past("refused-one", "person_public", name("فلان الفلاني", 9, 9)),
		// Refused, however seldom it was named, or meant.
		past("refused-seldom", "person_public", name("فلان الفلاني", 1, 1)),
		past("refused-shared", "person_public", name("فلان الفلاني", 4, 12)),
		// The refused name stood for it now and then only.
		past("refused-aside", "person_public", name("علان العلاني", 20, 20), name("فلان الفلاني", 2, 12)),
		// These came back although they were refused: off again, unless
		// somebody keeps one, or it was on the list before.
		past("undone", "person_public", name("فلان الفلاني", 2, 2)),
		past("undone-kept", "person_public", name("فلان الفلاني", 2, 2)),
		past("undone-ours", "person_public", name("فلان الفلاني", 2, 2)),
		// Only its short title was refused, a word of the texts.
		past("prime-minister", "position", name("Prime Minister", 30, 30), PastSpelling{Text: "رئيس الوزراء", Linked: 5, All: 5, learned: true, texts: 5, meant: 5}),
		// Named by a general word only: it comes back, the word as a hint.
		past("prime-minister-office", "position", name("المكتب", 40, 100)),
	}, PastSince{
		Refused: func(norm, typ string) bool {
			return typ == "person_public" && norm == textnorm.Normalize("فلان الفلاني") || typ == "position" && norm == textnorm.Normalize("رئيس الوزراء")
		},
		Keep: func(id string) bool { return id == "basra-oil-co" || id == "undone-kept" },
		Made: func(id string) time.Time {
			if id == "undone-ours" {
				return first.Add(time.Hour)
			}
			return first
		},
		Named: func(id string) int { return map[string]int{"oil-ministry": 20, "tigris": 500}[id] },
	})
	type want struct {
		fate          PastFate
		into, from    string
		name, ar      string
		sure, hints   []string
		takenByOthers int
	}
	wants := map[string]want{
		"asiacell":              {fate: PastSame, into: "asiacell", sure: []string{"آسيا سيل"}, hints: []string{"الشبكة", "زاكو"}},
		"asia":                  {fate: PastSame, into: "asiacell", sure: []string{"asia cell"}},
		"basra-oil-company":     {fate: PastFormer, into: "basra-oil-co", sure: []string{"نفط البصرة"}},
		"ministry-of-oil":       {fate: PastBack, into: "ministry-of-oil", from: "oil-ministry", sure: []string{"النفط العراقية"}},
		"tigris-river":          {fate: PastFormer, into: "tigris"},
		"iraqi-oil-ministry":    {fate: PastFormer, into: "ministry-of-oil"},
		"al-najaf-sc":           {fate: PastNew, into: "al-najaf-sc", name: "Al Najaf Sc", sure: []string{"نادي النجف"}, takenByOthers: 1},
		"korek":                 {fate: PastNew, into: "korek", name: "Korek Telecom", ar: "كورك", sure: []string{"korek"}, takenByOthers: 1},
		"korek-2":               {fate: PastNew, into: "korek-2", name: "Korek 2", takenByOthers: 1},
		"somebody":              {fate: PastPrivate, into: "somebody"},
		"refused-one":           {fate: PastRefused, into: "refused-one"},
		"refused-seldom":        {fate: PastRefused, into: "refused-seldom"},
		"refused-shared":        {fate: PastRefused, into: "refused-shared"},
		"refused-aside":         {fate: PastNew, into: "refused-aside", name: "Refused Aside", ar: "علان العلاني"},
		"undone":                {fate: PastUndone, into: "undone"},
		"undone-kept":           {fate: PastSame, into: "undone-kept", hints: []string{"فلان الفلاني"}},
		"undone-ours":           {fate: PastSame, into: "undone-ours", takenByOthers: 1},
		"prime-minister":        {fate: PastRefused, into: "prime-minister"},
		"prime-minister-office": {fate: PastNew, into: "prime-minister-office", name: "Prime Minister Office", hints: []string{"المكتب"}},
	}
	if len(steps) != len(wants) || steps[0].Past.ID != "asiacell" {
		t.Fatalf("%d steps, want %d, the most named first", len(steps), len(wants))
	}
	for _, s := range steps {
		w := wants[s.Past.ID]
		if s.Fate != w.fate || s.Into != w.into || s.From != w.from || s.Name != w.name || s.NameAR != w.ar || !slices.Equal(s.Sure, w.sure) || !slices.Equal(s.Hints, w.hints) || s.Taken != w.takenByOthers {
			t.Errorf("%s: %+v\nwant %+v", s.Past.ID, s, w)
		}
		if s.ByWord != (s.Past.ID == "prime-minister") {
			t.Errorf("%s: refused by a word %v", s.Past.ID, s.ByWord)
		}
		if got := s.Past.Names(); s.Past.ID == "prime-minister" && !slices.Equal(got, []string{"Prime Minister"}) {
			t.Errorf("the registry's names: %v", got)
		}
	}
}
