package taxonomy

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func decided(id, status string, edit ...func(*Decided)) Decided {
	parent := ""
	if i := strings.LastIndex(id, "."); i > 0 {
		parent = id[:i]
	}
	d := Decided{ID: id, Parent: parent, EN: id[strings.LastIndex(id, ".")+1:], Status: status}
	for _, e := range edit {
		e(&d)
	}
	return d
}

func into(id string) func(*Decided)    { return func(d *Decided) { d.Into = id } }
func named(name string) func(*Decided) { return func(d *Decided) { d.EN = name } }
func file(d *Decided)                  { d.File = true }
func byHand(d *Decided)                { d.ByHand = true }

func plan(then, now []Decided, uses map[string]int) *PastPlan {
	keys := func(d Decided) []string { return []string{d.EN} }
	owner := map[string]string{}
	for _, d := range now {
		id := d.ID
		if d.Status == Merged {
			id = d.Into // a merge takes the names along
		}
		if _, ok := owner[d.EN]; !ok {
			owner[d.EN] = id
		}
	}
	return PlanPast(then, now, owner, uses, keys)
}

// TestPlanPast: every topic of the earlier list finds its place, and what was
// decided since stays.
func TestPlanPast(t *testing.T) {
	then := []Decided{
		decided("eco.fuel", Active),
		decided("eco.fuel.queues", Active),
		decided("eco.same", Active),
		decided("eco.prices", Active),
		decided("eco.water", Active),
		decided("eco.roads", Active),
		decided("eco.gone", Active),
		decided("eco.rests", Active),
		decided("eco.proposed", Active),
		decided("eco.nameless", Active, named("refused since")),
		decided("lost.child", Active),
		decided("eco.petrol", Merged, into("eco.fuel")),
		decided("eco.petrols", Merged, into("eco.petrol")),
		decided("eco.toroads", Merged, into("eco.roads")),
		decided("eco.tofile", Merged, into("eco.jobs")),
		decided("eco.nowhere", Merged, into("eco.unknown")),
		decided("eco.togossip", Merged, into("eco.gossip")),
		decided("eco.gossip", Rejected),
		decided("eco.liked", Rejected),
	}
	now := []Decided{
		decided("eco", Active, file),
		decided("eco.jobs", Active, file),
		decided("eco.same", Active),
		decided("eco.costs", Active, named("prices")),      // a former ID, although more readings carry it
		decided("eco.h2o", Active, named("water"), byHand), // a person's: stays
		decided("eco.streets", Active, named("roads")),
		decided("eco.streets.holes", Candidate), // it has a sub-topic: stays
		decided("eco.gone", Rejected),
		decided("eco.rests", Candidate, func(d *Decided) { d.Rests = true }), // too few texts carried it: only new ones bring it back
		decided("eco.proposed", Candidate, func(d *Decided) { d.Seen = 2 }),
		decided("eco.queue", Candidate, named("queues"), func(d *Decided) { d.Seen = 1 }),
		decided("eco.no", Rejected, named("refused since")),
		decided("eco.benzin", Candidate, named("petrol")),
		decided("eco.rumours", Candidate, named("gossip")),
		decided("eco.liked", Active),
		decided("eco.new", Candidate),
	}
	uses := map[string]int{"eco.prices": 4, "eco.costs": 10, "eco.water": 3, "eco.h2o": 8, "eco.roads": 100, "eco.streets": 1,
		"eco.fuel": 5, "eco.petrol": 6, "eco.petrols": 1, "eco.fuel.queues": 30, "eco.queue": 2, "eco.proposed": 3}
	p := plan(then, now, uses)
	got := map[string]string{}
	for _, x := range append(p.Past, p.Today...) {
		got[x.ID] = strings.TrimSpace(fmt.Sprintf("%s %s %d", x.To, x.Into, x.Uses))
		if x.To == "" {
			got[x.ID] = fmt.Sprint("- ", x.Why)
		}
	}
	want := map[string]string{
		"eco.fuel": "active  12", "eco.fuel.queues": "active  32", "eco.same": fmt.Sprint("- ", PastSame), "eco.prices": "active  14",
		"eco.water": "merged eco.h2o 3", "eco.roads": "merged eco.streets 100", "eco.gone": fmt.Sprint("- ", PastSince), "eco.rests": fmt.Sprint("- ", PastSince), "eco.proposed": "active  3",
		"eco.nameless": "rejected  0", "lost.child": fmt.Sprint("- ", PastApart),
		"eco.petrol": "merged eco.fuel 0", "eco.petrols": "merged eco.fuel 0", "eco.toroads": "merged eco.streets 0", "eco.tofile": "merged eco.jobs 0",
		"eco.nowhere": fmt.Sprint("- ", PastApart), "eco.togossip": "rejected  0", "eco.gossip": "rejected  0", "eco.liked": fmt.Sprint("- ", PastSince),
		"eco.costs": "merged eco.prices 10", "eco.queue": "merged eco.fuel.queues 2", "eco.benzin": "merged eco.fuel 0", "eco.rumours": "rejected  0",
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s: %q, want %q", id, got[id], w)
		}
	}
	if len(got) != len(want) {
		t.Errorf("%d topics planned, want %d: %v", len(got), len(want), got)
	}

	// eco.fuel has too few readings, but a sub-topic with enough; eco.prices
	// takes the place of one on the list; eco.proposed waits.
	if held := p.Held(20, 5); !reflect.DeepEqual(held, map[string]bool{"eco.proposed": true}) {
		t.Errorf("held %v", held)
	}
	if held := p.Held(20, 2); len(held) != 0 {
		t.Errorf("held although proposed twice since: %v", held)
	}
	tax, err := Build("v", p.After(p.Held(20, 5)))
	if err != nil {
		t.Fatal(err)
	}
	if ids := strings.Join(tax.IDs(), " "); ids != "eco eco.jobs eco.same eco.h2o eco.streets eco.liked eco.fuel eco.fuel.queues eco.prices" {
		t.Errorf("the list afterwards: %s", ids)
	}
}

// TestPastCompare: what stands today where an approved topic of then stood.
func TestPastCompare(t *testing.T) {
	then := []Decided{decided("eco.fuel", Active), decided("eco.petrol", Merged, into("eco.fuel")), decided("eco.water", Active), decided("eco.same", Active),
		decided("eco.gossip", Rejected)}
	now := []Decided{decided("eco", Active, file), decided("war", Active, file), decided("eco.same", Active), decided("eco.h2o", Active, named("water")),
		decided("eco.queues", Active), decided("eco.fresh", Active), decided("eco.rare", Active), decided("eco.maybe", Candidate)}
	p := plan(then, now, map[string]int{"eco.h2o": 1})
	texts := []TwiceRead{
		{Post: true, Past: []string{"eco", "eco.petrol"}, Now: []string{"eco", "eco.queues"}},
		{Post: true, Past: []string{"eco.fuel"}, Now: []string{"eco.queues"}},
		{Post: true, Past: []string{"eco.fuel", "eco.petrol"}, Now: []string{"eco.queues", "eco.maybe"}},
		{Post: true, Past: []string{"eco.fuel"}, Now: []string{"eco.maybe", "eco"}},
		{Post: true, Past: []string{"eco.fuel"}, Now: []string{"eco", "@x"}},
		{Post: true, Past: []string{"eco.fuel"}, Now: []string{"war"}},
		{Post: true, Past: []string{"eco.fuel", "war"}, Now: []string{"war"}},
		{Post: true, Past: []string{"eco.fuel", "war.old", "@x"}, Now: []string{"war"}},
		{Post: true, Past: []string{"eco.fuel"}, Now: []string{"@x"}},
		{Post: true, Past: []string{"eco.water"}, Now: []string{"eco.h2o"}},
		{Post: true, Past: []string{"eco.gossip", "eco"}, Now: []string{"eco.fresh"}},
		{Post: true, Past: []string{"eco"}, Now: []string{"war", "eco"}},
		{Post: true, Past: []string{"eco"}, Now: []string{"war"}},
		{Post: true, Past: []string{"eco"}, Now: []string{"@x"}},
		{Post: true, Past: []string{"@x"}, Now: []string{"eco"}},
		{Past: []string{"eco"}, Now: []string{"eco.fresh"}},
		{Past: []string{"eco"}, Now: []string{"eco.fresh", "eco.rare"}},
		{Past: []string{"eco.same"}, Now: []string{"eco.same"}},
	}
	posts, comments, words := p.Compare(texts)
	if want := (PastStands{Texts: 15, Approved: 10, Same: 1, Listed: 3, Proposed: 1, Area: 1, Other: 3, None: 1, OtherStood: 1, OtherArea: 1, OtherNew: 1,
		Plain: 4, PlainSame: 1, PlainArea: 1, PlainNew: 1, PlainNone: 1}); posts != want {
		t.Errorf("posts %+v\nwant  %+v", posts, want)
	}
	if want := (PastStands{Texts: 3, Approved: 1, Same: 1, Plain: 2, PlainArea: 2}); comments != want {
		t.Errorf("comments %+v\nwant     %+v", comments, want)
	}
	if want := (PastWords{All: 5, SameID: 1, SameName: 1, SameTexts: 1, New: 1, Few: 1}); words != want {
		t.Errorf("words %+v\nwant  %+v", words, want)
	}
}
