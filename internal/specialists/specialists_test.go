package specialists

import (
	"math"
	"slices"
	"strconv"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
)

func reading(topics ...string) *core.Result { return &core.Result{Topics: topics} }

// TestTopicList: every topic but "other", in both languages, with the one it
// belongs to.
func TestTopicList(t *testing.T) {
	tax, err := taxonomy.New("t", []taxonomy.Topic{
		{ID: "services", EN: "Services", AR: "خدمات", Children: []taxonomy.Topic{{ID: "services.power", EN: "Power", AR: "كهرباء"}}},
		{ID: "other", EN: "Other", AR: "أخرى"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []topic{{"services", "Services / خدمات", "Services", "خدمات"}, {"services.power", "Power / كهرباء (Services / خدمات)", "Power", "كهرباء"}}
	if got := topicList(tax); !slices.Equal(got, want) {
		t.Errorf("got %v", got)
	}
}

// TestNearestTo: by the angle, not by the length, and only over the values
// that are kept.
func TestNearestTo(t *testing.T) {
	topics := [][]float32{{0, 9, 0}, {1, 1, 0}, {0.1, 0, 9}}
	near := func(dims, n int) []int {
		var units [][]float32
		for _, v := range topics {
			units = append(units, Unit(v, dims))
		}
		return nearestTo(Unit([]float32{5, 0, 0}, dims), units, n)
	}
	if got := near(3, 5); !slices.Equal(got, []int{1, 2, 0}) {
		t.Errorf("all values: %v", got)
	}
	// Without the third value the last topic points the same way as the text.
	if got := near(2, 2); !slices.Equal(got, []int{2, 1}) {
		t.Errorf("two values: %v", got)
	}
	if v := Unit([]float32{0, 0}, 2); v[0] != 0 || v[1] != 0 {
		t.Errorf("nothing: %v", v)
	}
}

func TestFound(t *testing.T) {
	many := make([]string, 0, candidates)
	for i := range candidates {
		many = append(many, "x"+strconv.Itoa(i))
	}
	near := slices.Clone(many)
	near[9], near[19], near[39] = "a", "b", "c"
	of := []Text{
		{First: reading("a", "b", "s"), Second: reading("b", "a", other)}, // a in 10, b in 20; s by one reading only
		{First: reading("c", "gone"), Second: reading("gone", "c", "a")},
		{First: reading(other), Second: reading(other)}, // no topic of the list: doesn't count
	}
	f := found(Posts, "w", of, [][]string{near, near, near})
	if f.Texts != 2 || f.Topics != 4 || f.Single != 2 || f.In != [4]float64{0, 0.25, 0.5, 0.75} || f.All != [4]float64{0, 0, 0.5, 0.5} || f.SingleIn != 0.5 ||
		f.Either != 2 || f.Every != [4]float64{} {
		t.Errorf("%+v", f)
	}
	// Every topic of either reading is near: nothing would be lost.
	of[0].First = reading("a", "b")
	if f := found(Posts, "w", of[:1], [][]string{near}); f.Every != [4]float64{0, 0, 1, 1} {
		t.Errorf("%+v", f)
	}
	if f := found(Posts, "w", nil, nil); f.In != [4]float64{} || math.IsNaN(f.SingleIn) {
		t.Errorf("no text: %+v", f)
	}
}

func TestPick(t *testing.T) {
	ids, scores := []string{"a", "b", "c", "d"}, []float64{0.5, 0.95, 0.2, 0.92}
	for i, want := range [][]string{{"b"}, {"b", "d"}, {"b", "d", "a"}, {"b", "d"}} {
		if got := rules[i].pick(ids, scores); !slices.Equal(got, want) {
			t.Errorf("%s: %v", rules[i].name, got)
		}
	}
	if got := rules[3].pick(ids[:1], scores); got != nil {
		t.Errorf("none is good enough: %v", got)
	}
}

// TestRead: a text in which nothing was found has the topic "other", as the
// model gives it.
func TestRead(t *testing.T) {
	of := []Text{
		{Request: 1, First: reading("services.power")}, {Request: 2, First: reading("services.power", "economy")},
		{Request: 3, First: reading(other)}, {Request: 4, First: reading("economy")},
	}
	picks := [][]string{{"services.power"}, {"services.water", "economy.prices"}, nil, nil}
	r := read(Posts, "w", of, func(i int) []string { return picks[i] })
	if r.Texts != 4 || r.InCommon.Same != 0.5 || r.Same.Same != 0.5 || r.Area.Same != 0.75 || r.Given.Today != 5 || r.Given.Both != 2 || r.Given.Only != 3 {
		t.Errorf("%+v", r)
	}
}

// TestBeyond: the names that both readings gave and the text doesn't have, by
// type. One may have left the list since.
func TestBeyond(t *testing.T) {
	reg := entities.New([]entities.Entity{{ID: "iraq", Name: "Iraq", Type: "place"}, {ID: "korek", Name: "Korek", Type: "brand"}}, []entities.Alias{{Alias: "كورك", EntityID: "korek"}}, nil)
	p := &pipeline.Pipeline{}
	p.SetEntities(reg)
	gave := func(ids ...string) *core.Result {
		r := &core.Result{}
		for _, id := range ids {
			r.Entities = append(r.Entities, core.Entity{ID: id, Name: id})
		}
		return r
	}
	of := []Text{
		{Request: 1, First: gave("iraq", "korek", "gone"), Second: gave("iraq", "korek", "gone"), own: reg.Find("كورك"), around: map[string]bool{"iraq": true}},
		{Request: 2, First: gave("korek", "iraq"), Second: gave("korek"), around: map[string]bool{}},
	}
	n := (&Trial{P: p}).names(Posts, of)
	if want := []Beyond{{"brand", 0, 1}, {noLonger, 0, 1}, {"place", 1, 0}}; !slices.Equal(n.Beyond, want) || n.Both != 4 || n.Clear != 1 || n.Around != 1 || n.Nowhere != 2 {
		t.Errorf("%+v", n)
	}
}

// TestLeft: what the names are that the list finds and today's model leaves
// out, by sort. Ambiguous finds don't count.
func TestLeft(t *testing.T) {
	reg := entities.New([]entities.Entity{{ID: "iraq", Name: "Iraq", Type: "place"}, {ID: "korek", Name: "Korek Telecom", Type: "brand", Tracked: true}, {ID: "zain", Name: "Zain", Type: "brand"}, {ID: "news", Name: "News One", Type: "media_outlet"}},
		[]entities.Alias{{Alias: "العراق", EntityID: "iraq"}, {Alias: "كورك", EntityID: "korek"}, {Alias: "كورك تيليكوم", EntityID: "korek"}, {Alias: "زين", EntityID: "zain", Ambiguous: true}, {Alias: "نيوز", EntityID: "news"}}, nil)
	text := func(s, page string) Text {
		return Text{First: &core.Result{}, Second: &core.Result{}, inside: reg.Inside(s), follow: map[string]bool{"korek": true}, own: reg.Find(s), spelt: reg.Spellings(s), page: namedIn(reg, page), begin: namedIn(reg, s[:min(len(s), 60)]), untagd: namedIn(reg, hashtag.ReplaceAllString(s, " "))}
	}
	of := []Text{
		text("خبر #العراق", "نيوز"),
		text("كورك تيليكوم في العراق زين", "نيوز"),
		text("تابعوا نيوز", "نيوز"),
		text("كلام كثير كلام كثير كلام كثير كلام كثير كلام كثير كورك", ""),
	}
	for range 36 {
		of = append(of, text("شي", ""))
	}
	// The second text's second reading is full: what it lacks may have been cut.
	of[1].Second.Entities = make([]core.Entity, prompt.MaxEntities)
	given := make([]map[string]bool, len(of))
	given[1] = map[string]bool{"iraq": true}
	var n Names
	n.left(reg, of, given)
	want := []Left{{"brand", 2, 2}, {"place", 1, 2}, {"media_outlet", 1, 1}, {sorts[1], 2, 2}, {sorts[2], 1, 2}, {sorts[3], 1, 1}, {sorts[4], 1, 1}, {sorts[5], 1, 1}, {sorts[6], 1, 1},
		{sortPlain, 1, 2}, {sortLong, 1, 1}, {sortFollowed, 2, 2}, {sortFull, 1, 2}}
	if !slices.Equal(n.Left, want) || n.Different != 3 || n.Ten != 4 {
		t.Errorf("%v, %d different, %d; want %v", n.Left, n.Different, n.Ten, want)
	}
}

// TestSortLong: several words of the right type count, unless they are the
// page's own name or stand only inside a longer name.
func TestSortLong(t *testing.T) {
	reg := entities.New([]entities.Entity{{ID: "uni", Name: "University of Baghdad", Type: "organization"}, {ID: "hospital", Name: "University of Baghdad Hospital", Type: "organization"}, {ID: "street", Name: "Street Ten", Type: "place"}},
		[]entities.Alias{{Alias: "University of Baghdad", EntityID: "uni"}, {Alias: "University of Baghdad Hospital", EntityID: "hospital"}, {Alias: "Street Ten", EntityID: "street"}}, nil)
	for _, c := range []struct {
		text, page, id, typ string
		want                bool
	}{
		{"University of Baghdad opens", "", "uni", "organization", true},
		{"University of Baghdad opens", "University of Baghdad", "uni", "organization", false},
		{"University of Baghdad Hospital opens", "", "uni", "organization", false},
		{"University of Baghdad Hospital opens", "", "hospital", "organization", true},
		{"Street Ten is closed", "", "street", "place", false},
	} {
		x := Text{spelt: reg.Spellings(c.text), page: namedIn(reg, c.page), begin: namedIn(reg, c.text), untagd: namedIn(reg, c.text), inside: reg.Inside(c.text)}
		if got := slices.Contains(x.sortsOf(c.id, c.typ, false), sortLong); got != c.want {
			t.Errorf("%q, page %q, %s: %v", c.text, c.page, c.id, got)
		}
	}
}
