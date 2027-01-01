package specialists

import (
	"errors"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/embed"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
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
	// What the list finds in the texts themselves: in all, those that only one
	// of the readings gave, and those that neither did.
	ClearAll, ClearOne, ClearNone    int
	UnsureAll, UnsureOne, UnsureNone int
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
	for _, x := range of {
		first, now1 := known(x.First)
		second, now2 := known(x.Second)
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
			switch isClear, found := own[id]; {
			case isClear:
				n.Clear++
			case found:
				n.Unsure++
			case x.around[id]:
				n.Around++
			default:
				n.Nowhere++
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
