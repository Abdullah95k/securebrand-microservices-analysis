package pipeline

import (
	"slices"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// Followed says whether an entity of our list, which a text names by these
// spellings, is one that a client follows: marked so in the list, or named so
// among the names of the portal's organisations (names; nil: none). Only
// counts may come from it, never which one.
func Followed(reg *entities.Registry, names *store.NameFinder, id string, spelt []string) bool {
	e, ok := reg.Get(id)
	return ok && (e.Tracked || slices.ContainsFunc(append([]string{e.Name, e.NameAR}, spelt...), names.Is))
}

// NameReadings are three readings of one text: twice the same request, and once
// with what its post's pictures and videos show.
type NameReadings struct {
	Request             int
	First, Again, Media *core.Result
	Text, Shown         string // its own text, and what is shown and said
}

// NamePlaces says where the names on our list stand that a reading gives or
// leaves out, so that a name lost for the pictures can be told from one that
// comes and goes by chance. Counts only.
type NamePlaces struct {
	Texts int
	// All three readings' names, each once a text.
	First, Again, Media int
	// Readings with as many names as are kept (prompt.MaxEntities): more may
	// have been cut.
	FirstFull, AgainFull, MediaFull int
	// Clear are the names that stand in the texts by a clear spelling, and how
	// many of them each reading gives.
	Clear, FirstClear, AgainClear, MediaClear int
	// Followed are those of them that a client follows, counted the same way.
	Followed, FirstFollowed, AgainFollowed, MediaFollowed int
	// Change is the share of Clear that the reading with the pictures gives, less
	// the mean share of the other two; Margin is twice its standard error.
	Change, Margin float64
	// Of Clear, those the reading with the pictures answered that the post isn't
	// about, and those it says nothing about; and the same of Sure, those that
	// both other readings give. Only a way asked about each name (NamedWay)
	// answers.
	No, Silent             int
	Sure, SureNo, SureGone int
	// Beside the first reading: what the second leaves out and has besides, and
	// what the one with the pictures does.
	AgainLost, AgainNew, MediaLost, MediaNew NamesBeside
}

// NamesBeside counts names by where they stand: in the text itself, else in what
// is shown or said; the rest stand in neither.
type NamesBeside struct{ All, Own, Shown int }

// PlacesOfNames counts them over the texts; names are those of the portal's
// organisations.
func PlacesOfNames(reg *entities.Registry, names *store.NameFinder, of []NameReadings) NamePlaces {
	n := NamePlaces{Texts: len(of)}
	current := func(ids []string) map[string]bool {
		out := map[string]bool{}
		for _, id := range ids {
			if e, ok := reg.Get(id); ok { // two may have become one since
				id = e.ID
			}
			out[id] = true
		}
		return out
	}
	given := func(r *core.Result) map[string]bool { return current(knownNames(r)) }
	found := func(text string) map[string]bool { // whether by a clear name
		out := map[string]bool{}
		for _, m := range reg.Find(text) {
			out[m.EntityID] = !m.Ambiguous
		}
		return out
	}
	one := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	changes := map[int][]float64{}
	for _, x := range of {
		first, again, media := given(x.First), given(x.Again), given(x.Media)
		not := current(x.Media.NotAbout)
		n.First, n.Again, n.Media = n.First+len(first), n.Again+len(again), n.Media+len(media)
		full := func(r *core.Result) int { return one(len(r.Entities) >= prompt.MaxEntities) }
		n.FirstFull, n.AgainFull, n.MediaFull = n.FirstFull+full(x.First), n.AgainFull+full(x.Again), n.MediaFull+full(x.Media)
		own, shown, spelt := found(x.Text), found(x.Shown), reg.Spellings(x.Text)
		for id, isClear := range own {
			if !isClear {
				continue
			}
			a, b, c := one(first[id]), one(again[id]), one(media[id])
			n.Clear++
			n.FirstClear, n.AgainClear, n.MediaClear = n.FirstClear+a, n.AgainClear+b, n.MediaClear+c
			no := one(c == 0 && not[id])
			silent := 1 - c - no
			n.No, n.Silent = n.No+no, n.Silent+silent
			if a+b == 2 {
				n.Sure, n.SureNo, n.SureGone = n.Sure+1, n.SureNo+no, n.SureGone+silent
			}
			if Followed(reg, names, id, spelt[id]) {
				n.Followed++
				n.FirstFollowed, n.AgainFollowed, n.MediaFollowed = n.FirstFollowed+a, n.AgainFollowed+b, n.MediaFollowed+c
			}
			changes[x.Request] = append(changes[x.Request], float64(c)-float64(a+b)/2)
		}
		besides := func(p *NamesBeside, these, those map[string]bool) {
			for id := range these {
				if those[id] {
					continue
				}
				p.All++
				if _, ok := own[id]; ok {
					p.Own++
				} else if _, ok := shown[id]; ok {
					p.Shown++
				}
			}
		}
		besides(&n.AgainLost, first, again)
		besides(&n.AgainNew, again, first)
		besides(&n.MediaLost, first, media)
		besides(&n.MediaNew, media, first)
	}
	if n.Clear > 0 {
		n.Change = (float64(n.MediaClear) - float64(n.FirstClear+n.AgainClear)/2) / float64(n.Clear)
		n.Margin = 2 * clusterError(changes, n.Change, n.Clear)
	}
	return n
}
