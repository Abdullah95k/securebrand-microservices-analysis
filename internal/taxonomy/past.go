package taxonomy

import (
	"cmp"
	"slices"
	"strings"
)

// The statuses of a topic of the dynamic list.
const (
	Active    = "active"
	Candidate = "candidate"
	Merged    = "merged"
	Rejected  = "rejected"
)

// Decided is a topic of a dynamic list as its newest decision left it.
type Decided struct {
	ID, Parent, EN, AR string
	Status             string
	// Into is the topic a merged one went into.
	Into string
	// File: the topic came with the taxonomy file, not from the model.
	File bool
	// ByHand: a person decided on it here, not the curation.
	ByHand bool
	// Seen is how often a candidate was proposed.
	Seen int
	// Rests: a candidate that was on the list and too few texts carried.
	Rests bool
}

// Build makes a taxonomy of the listed topics, in their order. A topic whose
// parent isn't among them is left out.
func Build(version string, listed []Decided) (*Taxonomy, error) {
	kids := map[string][]Topic{}
	for _, d := range listed {
		kids[d.Parent] = append(kids[d.Parent], Topic{ID: d.ID, EN: d.EN, AR: d.AR})
	}
	var build func(parent string, depth int) []Topic
	build = func(parent string, depth int) []Topic {
		if depth > MaxDepth {
			return nil
		}
		ts := kids[parent]
		for i := range ts {
			ts[i].Children = build(ts[i].ID, depth+1)
		}
		return ts
	}
	return New(version, build("", 1))
}

// PastWhy says why a past topic is brought back, or left alone.
type PastWhy int

// What becomes of a past topic.
const (
	PastBack   PastWhy = iota // its decision comes back
	PastKeeps                 // it comes back; today's topic of its name becomes a former ID of it
	PastFormer                // it becomes a former ID of today's topic of its name, which is the file's or decided by a person
	PastUnder                 // the same, because today's topic has sub-topics
	PastSame                  // today's list has it, with the same status
	PastSince                 // decided otherwise since: that stays
	PastApart                 // it has no place on today's list
)

// PastTopic is a topic with what becomes of it.
type PastTopic struct {
	Decided
	Why PastWhy
	// To is its status afterwards, "" when nothing about it changes. An
	// active one may still wait off the list as a candidate (Held).
	To string
	// Uses are the readings that carry it, then and since, with those of
	// the topics that go into it.
	Uses int
	// listed: it takes the place of a topic on today's list.
	listed bool
}

// PastPlan says how the decisions of an earlier topic list come back.
type PastPlan struct {
	// Past are the earlier list's topics, parents first; Today those of
	// today's that follow one of them.
	Past, Today []PastTopic
	// Now is today's list, in its order.
	Now  []Decided
	now  map[string]*Decided
	fate map[string]*PastTopic
}

// PlanPast plans how the decisions of an earlier list (its topics' newest
// ones) come back into today's: what was approved, merged or rejected then
// needn't be decided again. A decision made since stays. now is today's list
// in its order, owner gives the topic that has a name (by key) today, and
// uses how many readings carry each ID. A topic known today under another ID
// gets its earlier one back, and today's becomes a former ID of it; today's
// stays when it came with the file, when a person decided on it, or when it
// has sub-topics.
func PlanPast(then, now []Decided, owner map[string]string, uses map[string]int, keys func(Decided) []string) *PastPlan {
	p := &PastPlan{Now: now, now: map[string]*Decided{}, fate: map[string]*PastTopic{}}
	nowKids, pastKids, past := map[string]bool{}, map[string]bool{}, map[string]*Decided{}
	for i := range now {
		d := &now[i]
		p.now[d.ID] = d
		if d.Status == Active || d.Status == Candidate {
			nowKids[d.Parent] = true
		}
	}
	for i := range then {
		d := &then[i]
		past[d.ID] = d
		if d.Status == Active {
			pastKids[d.Parent] = true
		}
	}
	total := map[string]int{}
	for id, n := range uses {
		end := id
		for range 20 {
			d := past[end]
			if d == nil || d.Status != Merged {
				break
			}
			end = d.Into
		}
		total[end] += n
	}
	rank := map[string]int{Active: 0, Merged: 1, Rejected: 2}
	order := slices.Clone(then)
	slices.SortFunc(order, func(a, b Decided) int {
		return cmp.Or(cmp.Compare(rank[a.Status], rank[b.Status]), cmp.Compare(Depth(a.ID), Depth(b.ID)),
			cmp.Compare(total[b.ID], total[a.ID]), cmp.Compare(a.ID, b.ID))
	})

	// named is today's topic of a name of d, where merges end; nil when none
	// has it, or d itself does.
	named := func(d Decided) *Decided {
		for _, k := range keys(d) {
			o := p.now[owner[k]]
			for i := 0; o != nil && o.Status == Merged && i < 20; i++ {
				o = p.now[o.Into]
			}
			if o == nil {
				continue
			}
			if o.ID == d.ID || p.fate[o.ID] != nil {
				return nil
			}
			if x := past[o.ID]; x != nil && x.Status == Active {
				return nil // the earlier list had both: two topics
			}
			return o
		}
		return nil
	}
	p.Past = make([]PastTopic, 0, len(order))
	p.Today = make([]PastTopic, 0, len(now)) // fate points into both
	follow := func(d *Decided, to, into string) {
		t := PastTopic{Decided: *d, To: to, Uses: uses[d.ID]}
		t.Into = into
		p.Today = append(p.Today, t)
		p.fate[d.ID] = &p.Today[len(p.Today)-1]
	}
	for _, d := range order {
		p.Past = append(p.Past, PastTopic{Decided: d, To: d.Status, Uses: total[d.ID]})
		t := &p.Past[len(p.Past)-1]
		if n := p.now[d.ID]; n != nil && (n.Status != Candidate || n.Rests) {
			t.To, t.Why = "", PastSince
			if n.Status == d.Status {
				t.Why = PastSame
			}
			continue
		}
		if n := p.now[d.ID]; n != nil {
			t.Seen = n.Seen
		}
		o := named(d)
		switch {
		case d.Status != Active:
			// A name proposed again since has its answer.
			if o != nil && o.Status == Candidate {
				follow(o, d.Status, d.Into)
			}
		case !p.placed(d):
			t.To, t.Why = "", PastApart
		case o == nil:
		case o.Status == Rejected:
			t.To, t.Why = Rejected, PastSince
		case o.Status == Candidate:
			t.Uses, t.Seen, t.Why = t.Uses+uses[o.ID], t.Seen+o.Seen, PastKeeps
			follow(o, Merged, d.ID)
		case (o.File || o.ByHand || nowKids[o.ID]) && pastKids[d.ID]:
			t.To, t.Why = "", PastApart
		case o.File || o.ByHand:
			t.To, t.Into, t.Why = Merged, o.ID, PastFormer
		case nowKids[o.ID]:
			t.To, t.Into, t.Why = Merged, o.ID, PastUnder
		default:
			t.Uses, t.Why, t.listed = t.Uses+uses[o.ID], PastKeeps, true
			follow(o, Merged, d.ID)
		}
		p.fate[d.ID] = t
	}
	for _, ts := range [][]PastTopic{p.Past, p.Today} {
		for i := range ts {
			t := &ts[i]
			if t.To != Merged {
				continue
			}
			into, status := p.end(t.Into)
			switch {
			case status == Rejected:
				t.To, t.Into = Rejected, ""
			case into == "" || into == t.ID:
				t.To, t.Why = "", PastApart
			default:
				t.Into = into
			}
		}
	}
	return p
}

// placed reports whether a topic has a place on the list: its ID is under its
// parent's, which is on the list or comes back.
func (p *PastPlan) placed(d Decided) bool {
	if Depth(d.ID) > MaxDepth {
		return false
	}
	if d.Parent == "" {
		return true
	}
	if !strings.HasPrefix(d.ID, d.Parent+".") {
		return false
	}
	if f := p.fate[d.Parent]; f != nil && f.To != "" {
		return f.To == Active
	}
	n := p.now[d.Parent]
	return n != nil && n.Status == Active
}

// end follows a topic's merges, those planned and those made, and gives the
// topic they end at with its status; "" when there is none.
func (p *PastPlan) end(id string) (string, string) {
	for range 20 {
		if f := p.fate[id]; f != nil && f.To != "" {
			if f.To != Merged {
				return id, f.To
			}
			id = f.Into
			continue
		}
		n := p.now[id]
		if n == nil {
			return "", ""
		}
		if n.Status != Merged {
			return id, n.Status
		}
		id = n.Into
	}
	return "", ""
}

// Held gives the topics that come back but wait off the list as candidates:
// fewer than least readings carry them, and they were proposed fewer than
// proposed times since. One that takes the place of a topic on today's list
// never waits, nor one with a sub-topic that doesn't.
func (p *PastPlan) Held(least, proposed int) map[string]bool {
	held := map[string]bool{}
	for i := len(p.Past) - 1; i >= 0; i-- { // sub-topics first
		t := &p.Past[i]
		if t.To != Active {
			continue
		}
		if _, ok := held[t.ID]; !ok {
			held[t.ID] = t.Uses < least && t.Seen < proposed && !t.listed
		}
		if !held[t.ID] {
			held[t.Parent] = false
		}
	}
	for id, h := range held {
		if !h {
			delete(held, id)
		}
	}
	return held
}

// After is the list once the plan is carried out, but for the topics held.
func (p *PastPlan) After(held map[string]bool) []Decided {
	var out []Decided
	for _, d := range p.Now {
		if f := p.fate[d.ID]; d.Status == Active && (f == nil || f.To == "") {
			out = append(out, d)
		}
	}
	for _, t := range p.Past {
		if t.To == Active && !held[t.ID] {
			out = append(out, t.Decided)
		}
	}
	return out
}

// TwiceRead is a text read then and since, unchanged, with the topics of
// both readings.
type TwiceRead struct {
	Post      bool
	Past, Now []string
}

// PastStands counts what the texts read twice carry today where the earlier
// list's approved topics stood.
type PastStands struct {
	// Texts read twice; Approved: with a topic approved then. Of those,
	// today: the same one (also under today's ID), another one approved
	// since, one only proposed since, only a topic of the file in the same
	// area, one in another area, or none.
	Texts, Approved, Same, Listed, Proposed, Area, Other, None int
	// OtherStood, OtherArea and OtherNew split Other by all that stood then,
	// not only what was approved: today's topic did too, only its area did,
	// or neither.
	OtherStood, OtherArea, OtherNew int
	// Plain are the texts with topics then, none of them approved; of those,
	// today: one of the same, only one in the same area, only ones in other
	// areas, or none. That is what two readings of a text differ by anyway.
	Plain, PlainSame, PlainArea, PlainNew, PlainNone int
}

// PastWords says how the topics approved since relate to the earlier list's.
type PastWords struct {
	// All approved since: with an ID, or else a name, the earlier list has
	// approved too; those that mostly (in half of their texts read twice, and
	// at least 3) stand where one of its topics stood; the others; and those
	// with fewer than 3 texts.
	All, SameID, SameName, SameTexts, New, Few int
}

// wordsLeast is how many texts read twice a topic needs to be compared.
const wordsLeast = 3

// Compare compares the two readings of the texts read twice, for posts and
// for comments, and the topics approved since with the earlier list's.
func (p *PastPlan) Compare(texts []TwiceRead) (posts, comments PastStands, words PastWords) {
	past := map[string]*PastTopic{}
	for i := range p.Past {
		past[p.Past[i].ID] = &p.Past[i]
	}
	// approved is the approved topic of the earlier list an ID stands for.
	approved := func(id string) string {
		for range 20 {
			t := past[id]
			if t == nil {
				return ""
			}
			switch t.Status {
			case Active:
				return id
			case Merged:
				id = t.Into
				if t.To == Merged {
					id = t.Into
				}
			default:
				return ""
			}
		}
		return ""
	}
	since := map[string]bool{}
	for _, d := range p.Now {
		if d.Status == Active && !d.File {
			since[d.ID] = true
		}
	}
	with, beside := map[string]int{}, map[string]map[string]int{}
	for _, t := range texts {
		c := &comments
		if t.Post {
			c = &posts
		}
		c.Texts++
		then, areas := map[string]bool{}, map[string]bool{}
		stood, stoodAreas := map[string]bool{}, map[string]bool{} // approved or not
		for _, id := range t.Past {
			if strings.HasPrefix(id, "@") {
				continue
			}
			top, _, _ := strings.Cut(id, ".")
			stood[id], stoodAreas[top] = true, true
			if a := approved(id); a != "" {
				then[a] = true
				top, _, _ = strings.Cut(a, ".")
				areas[top] = true
			}
		}
		var same, listed, proposed, area, other, again, near, any bool
		for _, id := range t.Now {
			if strings.HasPrefix(id, "@") {
				continue
			}
			if since[id] {
				with[id]++
				for a := range then {
					if beside[id] == nil {
						beside[id] = map[string]int{}
					}
					beside[id][a]++
				}
			}
			end, _ := p.end(id)
			n := p.now[id]
			top, _, _ := strings.Cut(id, ".")
			any, again, near = true, again || stood[id], near || stoodAreas[top]
			switch {
			case then[id] || then[end] || p.standsFor(then, end):
				same = true
			case since[id]:
				listed = true
			case n == nil || n.Status == Candidate:
				proposed = true
			case areas[top]:
				area = true
			default:
				other = true
			}
		}
		if len(then) == 0 {
			if len(stood) == 0 {
				continue
			}
			c.Plain++
			switch {
			case again:
				c.PlainSame++
			case near:
				c.PlainArea++
			case any:
				c.PlainNew++
			default:
				c.PlainNone++
			}
			continue
		}
		c.Approved++
		switch {
		case same:
			c.Same++
		case listed:
			c.Listed++
		case proposed:
			c.Proposed++
		case area:
			c.Area++
		case other:
			c.Other++
			switch {
			case again:
				c.OtherStood++
			case near:
				c.OtherArea++
			default:
				c.OtherNew++
			}
		default:
			c.None++
		}
	}
	named := map[string]bool{}
	for _, t := range p.Past {
		if t.Status == Active && t.Why == PastFormer {
			named[t.Into] = true
		}
	}
	for id := range since {
		words.All++
		most := 0
		for _, n := range beside[id] {
			most = max(most, n)
		}
		f := p.fate[id]
		switch {
		case past[id] != nil && past[id].Status == Active:
			words.SameID++
		case named[id] || (f != nil && f.To == Merged):
			words.SameName++
		case with[id] < wordsLeast:
			words.Few++
		case most >= wordsLeast && 2*most >= with[id]:
			words.SameTexts++
		default:
			words.New++
		}
	}
	return posts, comments, words
}

// standsFor reports whether one of the earlier list's topics becomes a former
// ID of a topic.
func (p *PastPlan) standsFor(then map[string]bool, id string) bool {
	for a := range then {
		if f := p.fate[a]; f != nil && f.To == Merged && f.Into == id {
			return true
		}
	}
	return false
}
