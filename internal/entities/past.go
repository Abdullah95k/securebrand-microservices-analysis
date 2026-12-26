package entities

import (
	"cmp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// PastEntity is an entity as readings from before this database began named
// it: its ID then, and its names: the registry's then, and the words of the
// texts for it (LearnPast).
type PastEntity struct {
	ID, Type string
	Mentions int
	// First is when a reading first carried the ID.
	First     time.Time
	Spellings []PastSpelling
	// Today is today's entity found in its place in texts read twice, with a
	// name like its own. Unlike are those with another name: too little to
	// say they are the same.
	Today  string
	Unlike []string
}

// PastSpelling is a name of an entity. Of the times it was named, All,
// Linked were this entity.
type PastSpelling struct {
	Text        string
	Linked, All int
	// learned from the texts read twice. Of those the word stands in, texts,
	// so many name the entity: meant.
	learned      bool
	texts, meant int
}

// A name that was the entity nearly every time was one of its sure names
// then: the registry linked by it alone. One that was only sometimes, or
// that was seen too seldom to tell, stays a hint, and the model decides from
// the context.
const (
	pastSureSeen  = 3
	pastSureShare = 0.9
	pastHintShare = 0.2
	// An everyday word ("كريم", "زين") mostly isn't the name where it stands:
	// a hint at most, and not even that when it hardly ever is.
	pastSureMeant = 0.5
	pastHintMeant = 0.05
)

func (s PastSpelling) sure() bool {
	return s.Linked >= pastSureSeen && float64(s.Linked) >= pastSureShare*float64(s.All) && float64(s.meant) >= pastSureMeant*float64(s.texts)
}

func (s PastSpelling) hint() bool {
	return float64(s.Linked) >= pastHintShare*float64(s.All) && float64(s.meant) >= pastHintMeant*float64(s.texts)
}

// PastFate is what a past entity becomes.
type PastFate string

// The fates: its ID is known today; the entity is known today under another
// ID, and one of the two becomes a former ID of the other (PastFormer:
// today's stays; PastBack: the past one stays, as more readings carry it);
// it comes back as it was; or it is left out: a private person, or refused
// since. PastUndone came back although its name was refused since (the version
// of 26 December let seldom named ones through): it is taken off again.
const (
	PastSame    PastFate = "same"
	PastFormer  PastFate = "former"
	PastBack    PastFate = "back"
	PastNew     PastFate = "new"
	PastPrivate PastFate = "private"
	PastRefused PastFate = "refused"
	PastUndone  PastFate = "undone"
)

// PastStep is what to do with one past entity.
type PastStep struct {
	Past PastEntity
	Fate PastFate
	// Into is the entity that gets the spellings: the ID itself unless the
	// fate is PastFormer (or a merge since).
	Into string
	// From is today's entity that becomes a former ID of it (PastBack).
	From string
	// Name and NameAR are a new entity's.
	Name, NameAR string
	// Sure and Hints are the spellings to add. Taken counts those left out
	// as another entity has them.
	Sure, Hints []string
	Taken       int
	// ByWord: of a refused one, only a word of the texts was refused since
	// ("رئيس الوزراء" alone), not the name the registry had for it.
	ByWord bool
	// RefusedAs are its names that were refused since. Accepted: a person
	// wants it back all the same (PastSince.Accepted).
	RefusedAs []string
	Accepted  bool
}

// PastSince is what was decided since: names refused as an entity of a type,
// and entities that keep their ID (a person's decision, the owner's list, or
// followed by a client). Named says how many readings carry an ID since.
type PastSince struct {
	Refused func(norm, typ string) bool
	Keep    func(id string) bool
	Named   func(id string) int
	// Made is when today's entity was made: one that came back has the time
	// of its first past reading.
	Made func(id string) time.Time
	// Accepted are those a person wants back although a name of theirs was
	// refused. It can be nil.
	Accepted func(id string) bool
}

func (s PastSince) cameBack(p PastEntity) bool {
	return s.Made != nil && !p.First.IsZero() && s.Made(p.ID).Equal(p.First)
}

// PlanPast decides what becomes of the past entities, the most named first.
// What was decided since wins over the past.
func PlanPast(reg *Registry, past []PastEntity, since PastSince) []PastStep {
	past = slices.Clone(past)
	slices.SortFunc(past, func(a, b PastEntity) int {
		return cmp.Or(cmp.Compare(b.Mentions, a.Mentions), cmp.Compare(a.ID, b.ID))
	})
	// Who has a name, today's entities and those already planned.
	owners := map[string][]string{}
	for norm, ids := range reg.aliases {
		owners[norm] = slices.Clone(ids)
	}
	// Today's entities whose place a past one takes (PastBack), and those
	// the past knew by the same ID: they are both, and stay.
	moved, both := map[string]string{}, map[string]bool{}
	for _, p := range past {
		if e, ok := reg.Get(p.ID); ok {
			both[e.ID] = true
		}
	}
	now := func(id string) string { return cmp.Or(moved[id], id) }
	steps := make([]PastStep, 0, len(past))
	for _, p := range past {
		own, words := p.refused(since)
		st := PastStep{Past: p, Into: p.ID, RefusedAs: append(own, words...)}
		if len(st.RefusedAs) > 0 && since.Accepted != nil && since.Accepted(p.ID) {
			// The words of the texts stay refused: "رئيس الوزراء" alone
			// doesn't say which one.
			st.Accepted = true
			p.Spellings = slices.DeleteFunc(slices.Clone(p.Spellings), func(s PastSpelling) bool { return s.learned && slices.Contains(words, s.Text) })
		}
		name, ar := pastNames(p)
		if e, ok := reg.Get(p.ID); ok && e.ID == p.ID && len(own) > 0 && !st.Accepted && !since.Keep(p.ID) && since.cameBack(p) {
			st.Fate = PastUndone
		} else if ok {
			st.Fate, st.Into = PastSame, now(e.ID)
		} else if p.Type == "person_private" {
			st.Fate = PastPrivate
		} else if len(st.RefusedAs) > 0 && !st.Accepted {
			st.Fate, st.ByWord = PastRefused, len(own) == 0
		} else if self := reg.pastSelf(p, name); self != "" {
			if both[self] || moved[self] != "" || since.Keep(self) || since.Named(self) > p.Mentions {
				st.Fate, st.Into = PastFormer, now(self)
			} else {
				st.Fate, st.From, moved[self] = PastBack, self, p.ID
				for norm, ids := range owners {
					if i := slices.Index(ids, self); i >= 0 {
						owners[norm] = slices.Replace(ids, i, i+1, p.ID)
					}
				}
			}
		} else {
			st.Fate, st.Name, st.NameAR = PastNew, name, ar
		}
		if st.Fate == PastPrivate || st.Fate == PastRefused || st.Fate == PastUndone {
			steps = append(steps, st)
			continue
		}
		if st.Fate == PastNew {
			// Its own names are names of it (Registry.New), whoever else has
			// them: one another entity has isn't one of its own.
			if free(owners, st.NameAR, p.ID) {
				claim(owners, st.NameAR, p.ID)
			} else {
				st.NameAR = ""
			}
			if free(owners, st.Name, p.ID) {
				claim(owners, st.Name, p.ID)
			} else {
				// The ID is unique, and says what it is.
				st.Name = p.ID
			}
		}
		sp := slices.Clone(p.Spellings)
		slices.SortFunc(sp, func(a, b PastSpelling) int {
			return cmp.Or(cmp.Compare(b.Linked, a.Linked), cmp.Compare(a.Text, b.Text))
		})
		for _, s := range sp {
			norm := textnorm.Normalize(s.Text)
			switch {
			case norm == "" || !s.hint():
			case slices.ContainsFunc(NameKeys(s.Text), func(k string) bool { return slices.Contains(owners[k], st.Into) }):
				// It has the name already, or finds it without the "و" or "ال".
			case !free(owners, s.Text, st.Into):
				st.Taken++
			case s.sure():
				st.Sure = append(st.Sure, s.Text)
				claim(owners, s.Text, st.Into)
			default:
				st.Hints = append(st.Hints, s.Text)
				claim(owners, s.Text, st.Into)
			}
		}
		steps = append(steps, st)
	}
	return steps
}

// refused are its names that were refused since: those the registry had for
// it, and the sure words of the texts. The registry's name counts however seldom it
// was named; one that stood for it only now and then, beside its real name,
// doesn't.
func (p PastEntity) refused(since PastSince) (own, words []string) {
	for _, s := range p.Spellings {
		switch {
		case !s.sure() && (s.learned || 2*s.Linked < p.Mentions) || !since.Refused(textnorm.Normalize(s.Text), p.Type):
		case s.learned:
			words = append(words, s.Text)
		default:
			own = append(own, s.Text)
		}
	}
	return own, words
}

// Names are the names the registry had for it: what a reading taken over
// calls it.
func (p PastEntity) Names() []string {
	var out []string
	for _, s := range p.Spellings {
		if !s.learned {
			out = append(out, s.Text)
		}
	}
	return out
}

func free(owners map[string][]string, name, id string) bool {
	norm := textnorm.Normalize(name)
	return norm != "" && !slices.ContainsFunc(owners[norm], func(o string) bool { return o != id })
}

func claim(owners map[string][]string, name, id string) {
	if norm := textnorm.Normalize(name); !slices.Contains(owners[norm], id) {
		owners[norm] = append(owners[norm], id)
	}
}

// pastSelf is today's entity that a past one unknown by its ID is: the one
// found in its place, or by its sure names: most of the times it was named by
// one that today's list has, that is the entity's. "" when it isn't there, or
// that can't be told.
func (r *Registry) pastSelf(p PastEntity, name string) string {
	if e, ok := r.Get(p.Today); ok {
		return e.ID
	}
	votes, total := map[string]int{}, 0
	for _, s := range append(slices.Clone(p.Spellings), PastSpelling{Text: name, Linked: pastSureSeen, All: pastSureSeen}) {
		if !s.sure() {
			continue
		}
		if e, ok := r.Get(r.Link("", s.Text)); ok && SameSort(e.Type, p.Type) {
			votes[e.ID] += s.Linked
			total += s.Linked
		}
	}
	for id, n := range votes {
		if 3*n > 2*total {
			return id
		}
	}
	return ""
}

// SameSort reports whether two types can be the same entity: the model calls
// a company a brand once and an organisation the next time, but a town is
// never the club of its name.
func SameSort(a, b string) bool {
	company := func(t string) bool {
		return t == "brand" || t == "product" || t == "organization" || t == "media_outlet"
	}
	return a == b || company(a) && company(b)
}

// pastNames are the names to show: the Latin and the Arabic one it was
// linked by most. Without a Latin one it is read from the ID, which was made
// from the English name.
func pastNames(p PastEntity) (name, ar string) {
	var latin, arabic int
	for _, s := range p.Spellings {
		if !s.sure() {
			continue
		}
		switch textnorm.SpellingScript(s.Text) {
		case "latin":
			if s.Linked > latin {
				name, latin = strings.TrimSpace(s.Text), s.Linked
			}
		case "arabic":
			if s.Linked > arabic {
				ar, arabic = strings.TrimSpace(s.Text), s.Linked
			}
		}
	}
	if name == "" {
		words := strings.Split(p.ID, "-")
		for i, w := range words {
			if rs := []rune(w); len(rs) > 0 {
				rs[0] = unicode.ToUpper(rs[0])
				words[i] = string(rs)
			}
		}
		name = strings.Join(words, " ")
	}
	return name, ar
}
