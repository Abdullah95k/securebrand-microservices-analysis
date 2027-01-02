package specialists

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/embed"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
)

// Names is what our own list of names finds in texts without any model, beside
// the names of that list that today's two readings gave. Today's model is shown
// what the list finds and decides which are meant, so it agrees with the list
// more than a person might.
type Names struct {
	Kind  string
	Texts int
	// Both readings gave so many names of the list. The list finds Clear of
	// them in the text by a name that only they have, Unsure by one that means
	// other things too, Around not in the text but in its post, its page's
	// name or the comment it answers, and Nowhere not at all.
	Both, Clear, Unsure, Around, Nowhere int
	// Given are the names of the list in today's first reading.
	Given int
	// Beyond are those Around and Nowhere by their type: a text speaks of them
	// without the name.
	Beyond []Beyond
	// What the list finds in the texts themselves: in all, those that only one
	// of the readings gave, and those that neither did.
	ClearAll, ClearOne, ClearNone    int
	UnsureAll, UnsureOne, UnsureNone int
	// Left is what the clear finds are that neither gave, beside all of them.
	Left []Left
	// Different names are among these, and the ten most frequent make up Ten.
	Different, Ten int
	// OffList are the names both gave that aren't on the list: lost without a
	// model.
	OffList int
	// MoodAsText: of the names of the list that both gave, those toward which
	// the first reading has the same mood as in the text as a whole. MoodAgain:
	// those toward which the second reading has the same mood as the first.
	MoodAsText, MoodAgain int
	// The same names of the list as today's first reading, in a text: today's
	// second, the list's clear ones, and all it finds.
	Again, ListClear, ListAll pipeline.Agreement
}

// Left counts the list's clear finds of one sort: those that neither reading
// gave, of all.
type Left struct {
	What      string
	None, All int
}

// Beyond counts the names of one type that both readings gave and the text
// itself doesn't have.
type Beyond struct {
	Type            string
	Around, Nowhere int
}

// noLonger is the type of a name that was on the list when the text was read.
const noLonger = "no longer on the list"

// sorts are what a clear find can be, besides its type.
var sorts = []string{"one word of up to 3 letters", "one word of 4 or 5", "one word of 6 or more", "several words",
	"only in hashtags", "also in the page's own name", fmt.Sprintf("only after the first %d letters", TextMost), "found in over 5% of the texts",
	"only inside a longer name of the list", sortPlain, sortLong, sortFollowed, sortFull}

// sortPlain is a find that nothing excuses: it has more than 3 letters, stands
// in the text itself and near its beginning, isn't the page's own name, isn't
// found everywhere, and isn't only a part of a longer name. What neither
// reading gave of these is the most that can really be missing.
//
// sortLong is a find that code could take for a mention without any reading
// (proposed on 2 January 2027): several words are hardly chance, and these
// types are what clients ask about.
const (
	sortPlain = "none of these: more than 3 letters, in the text itself, not the page's, not frequent"
	sortLong  = "several words, a person, organization, media outlet or brand, not the page's nor inside a longer name"
)

var longTypes = []string{"person_public", "organization", "media_outlet", "brand"}

// A find can also be a name that a client follows, and stand in a text of which
// a reading holds as many names as are kept: there it may have been cut.
var (
	sortFollowed = "followed by a client"
	sortFull     = fmt.Sprintf("in a text with a reading of %d names, the most kept", prompt.MaxEntities)
)

// sortsOf says which of them one is.
func (x Text) sortsOf(id, typ string, often bool) []string {
	longest, words := 0, false
	for _, s := range x.spelt[id] {
		words = words || strings.Contains(s, " ")
		longest = max(longest, utf8.RuneCountInString(s))
	}
	out := []string{sorts[0]}
	switch {
	case words:
		out[0] = sorts[3]
	case longest > 5:
		out[0] = sorts[2]
	case longest > 3:
		out[0] = sorts[1]
	}
	for i, is := range []bool{!x.untagd[id], x.page[id], !x.begin[id], often, x.inside[id]} {
		if is {
			out = append(out, sorts[4+i])
		}
	}
	if len(out) == 1 && out[0] != sorts[0] {
		out = append(out, sortPlain)
	}
	if words && slices.Contains(longTypes, typ) && !x.page[id] && !x.inside[id] {
		out = append(out, sortLong)
	}
	return out
}

// left counts the clear finds by what they are.
func (n *Names) left(reg *entities.Registry, of []Text, given []map[string]bool) {
	in, none, count := map[string]int{}, map[string]int{}, map[string]*Left{}
	for _, x := range of {
		for id := range x.spelt {
			in[id]++
		}
	}
	for i, x := range of {
		for _, m := range x.own {
			if m.Ambiguous {
				continue
			}
			e, _ := reg.Get(m.EntityID)
			what := append(x.sortsOf(m.EntityID, e.Type, 20*in[m.EntityID] > len(of)), e.Type)
			if x.follow[m.EntityID] {
				what = append(what, sortFollowed)
			}
			if max(len(x.First.Entities), len(x.Second.Entities)) >= prompt.MaxEntities {
				what = append(what, sortFull)
			}
			for _, w := range what {
				if count[w] == nil {
					count[w] = &Left{What: w}
				}
				count[w].All++
				if !given[i][m.EntityID] {
					count[w].None++
				}
			}
			if !given[i][m.EntityID] {
				none[m.EntityID]++
			}
		}
	}
	for _, w := range slices.Concat(entities.Types, sorts) {
		if c := count[w]; c != nil {
			n.Left = append(n.Left, *c)
		}
	}
	most := slices.Sorted(maps.Values(none))
	n.Different = len(most)
	for _, c := range most[max(0, len(most)-10):] {
		n.Ten += c
	}
}

// names counts what the list finds in the texts of a kind.
func (t *Trial) names(kind string, of []Text) Names {
	n := Names{Kind: kind, Texts: len(of)}
	reg := t.P.Entities()
	// Names of the list, by their ID today: two may have become one since.
	known := func(r *core.Result) (map[string]string, *core.Result) {
		mood, now := map[string]string{}, &core.Result{}
		for _, e := range r.Entities {
			if e.ID == "" {
				continue
			}
			if x, ok := reg.Get(e.ID); ok {
				e.ID = x.ID
			}
			if _, twice := mood[e.ID]; !twice {
				now.Entities = append(now.Entities, core.Entity{ID: e.ID})
			}
			mood[e.ID] = e.Sentiment
		}
		return mood, now
	}
	offList := func(r *core.Result) map[string]bool {
		out := map[string]bool{}
		for _, e := range r.Entities {
			if e.ID == "" {
				out[pipeline.NameKey(e)] = true
			}
		}
		return out
	}
	var again, clear, all []pipeline.TrialPair
	given := make([]map[string]bool, len(of)) // by either reading
	beyond := map[string]*Beyond{}
	for i, x := range of {
		first, now1 := known(x.First)
		n.Given += len(first)
		second, now2 := known(x.Second)
		given[i] = map[string]bool{}
		for _, r := range []map[string]string{first, second} {
			for id := range r {
				given[i][id] = true
			}
		}
		own := map[string]bool{} // found in the text: whether by a clear name
		sure, every := &core.Result{}, &core.Result{}
		for _, m := range x.own {
			own[m.EntityID] = !m.Ambiguous
			every.Entities = append(every.Entities, core.Entity{ID: m.EntityID})
			if !m.Ambiguous {
				sure.Entities = append(sure.Entities, core.Entity{ID: m.EntityID})
			}
			_, a := first[m.EntityID]
			_, b := second[m.EntityID]
			in, one, none := &n.UnsureAll, &n.UnsureOne, &n.UnsureNone
			if !m.Ambiguous {
				in, one, none = &n.ClearAll, &n.ClearOne, &n.ClearNone
			}
			*in++
			switch {
			case a != b:
				*one++
			case !a:
				*none++
			}
		}
		for id, mood := range first {
			other, ok := second[id]
			if !ok {
				continue
			}
			n.Both++
			if mood == x.First.Sentiment {
				n.MoodAsText++
			}
			if mood == other {
				n.MoodAgain++
			}
			isClear, found := own[id]
			if isClear {
				n.Clear++
				continue
			}
			if found {
				n.Unsure++
				continue
			}
			what := noLonger
			if e, ok := reg.Get(id); ok {
				what = e.Type
			}
			if beyond[what] == nil {
				beyond[what] = &Beyond{Type: what}
			}
			if x.around[id] {
				n.Around++
				beyond[what].Around++
			} else {
				n.Nowhere++
				beyond[what].Nowhere++
			}
		}
		off := offList(x.Second)
		for k := range offList(x.First) {
			if off[k] {
				n.OffList++
			}
		}
		again = append(again, pipeline.TrialPair{Request: x.Request, Today: now1, Other: now2})
		clear = append(clear, pipeline.TrialPair{Request: x.Request, Today: now1, Other: sure})
		all = append(all, pipeline.TrialPair{Request: x.Request, Today: now1, Other: every})
	}
	for _, t := range slices.Sorted(maps.Keys(beyond)) {
		n.Beyond = append(n.Beyond, *beyond[t])
	}
	n.left(reg, of, given)
	n.Again, n.ListClear, n.ListAll = sameNames(again), sameNames(clear), sameNames(all)
	return n
}

func sameNames(pairs []pipeline.TrialPair) (out pipeline.Agreement) {
	for _, a := range pipeline.Agreements(pairs) {
		if a.Field == pipeline.FieldNamesSame {
			out = a
		}
	}
	return out
}

// refused: the server won't take such a request, whatever the text, or the
// money is used up.
func refused(err error) bool {
	var s *embed.StatusError
	return errors.Is(err, ErrSpent) || errors.As(err, &s) && (s.Status == 401 || s.Status == 402 || s.Status == 403 || s.Status == 404)
}
