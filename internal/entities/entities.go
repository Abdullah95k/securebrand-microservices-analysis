// Package entities is the entity registry seen by the pipeline: canonical
// entities, their aliases in Arabic, English and Arabizi, which ones clients
// track, an alias matcher that finds them in text before any model is
// called, and the linking of model-reported names to registry ids.
package entities

import (
	"fmt"
	"maps"
	"math"
	"os"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/abdullah95k/securebrand-microservices-analysis/configs"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// Entity types the registry and the model use.
var Types = []string{"brand", "product", "organization", "person_public", "person_private", "position", "place", "event", "media_outlet", "other"}

// Entity is a canonical entity.
type Entity struct {
	ID           string
	Name         string
	NameAR       string
	Type         string
	PublicFigure bool
	// Tracked: at least one client tracks it (own brand, competitor, watch).
	Tracked bool
}

// Alias links a spelling to an entity. An ambiguous alias is a generic
// name that can mean other entities too ("رئيس الوزراء" is any country's
// prime minister): it is offered to the model as a hint marked ambiguous,
// but never links a name on its own and never makes an item urgent.
type Alias struct {
	Alias     string
	EntityID  string
	Ambiguous bool
	// Portal: known only from the portal's brands (portal.tracked_brands.v1).
	// It links a name like any other alias, but never takes one that an
	// entity has of its own, makes no comment be read as naming a tracked
	// entity, and opens no tagged name.
	Portal bool
}

// Registry is an immutable snapshot; the service swaps in a new one when
// the registry changes.
type Registry struct {
	entities map[string]*Entity
	// merged maps a merged entity to the one it was merged into.
	merged  map[string]string
	aliases map[string][]string // normalised alias -> entity ids
	// ambiguous marks (normalised alias, entity id) pairs that are generic.
	ambiguous map[string]bool
	// portal marks the pairs known only from the portal's brands.
	portal map[string]bool
	maxN   int
	// words counts the entities that have a word in one of their names.
	words map[string]int
}

func pairKey(norm, id string) string { return norm + "\x00" + id }

// New builds a registry snapshot. merged maps merged ids to their target.
func New(ents []Entity, aliases []Alias, merged map[string]string) *Registry {
	r := &Registry{entities: map[string]*Entity{}, merged: merged, aliases: map[string][]string{}, ambiguous: map[string]bool{},
		portal: map[string]bool{}, words: map[string]int{}}
	if r.merged == nil {
		r.merged = map[string]string{}
	}
	for i := range ents {
		e := ents[i]
		r.entities[e.ID] = &e
	}
	add := func(alias, id string, ambiguous bool) {
		norm := textnorm.Normalize(alias)
		if norm == "" {
			return
		}
		if ambiguous {
			r.ambiguous[pairKey(norm, id)] = true
		}
		for _, x := range r.aliases[norm] {
			if x == id {
				return
			}
		}
		r.aliases[norm] = append(r.aliases[norm], id)
		if n := len(strings.Fields(norm)); n > r.maxN {
			r.maxN = n
		}
	}
	for _, e := range ents {
		add(e.Name, e.ID, false)
		if e.NameAR != "" {
			add(e.NameAR, e.ID, false)
		}
	}
	portal := map[string][]string{} // normalised spelling -> entity ids
	for _, a := range aliases {
		if _, ok := r.entities[a.EntityID]; !ok {
			continue
		}
		if !a.Portal {
			add(a.Alias, a.EntityID, a.Ambiguous)
		} else if norm := textnorm.Normalize(a.Alias); !slices.Contains(portal[norm], a.EntityID) {
			portal[norm] = append(portal[norm], a.EntityID)
		}
	}
	// A spelling from the portal that is an entity's own sure name stays
	// that entity's. One that is a generic name, or comes for several
	// entities, is ambiguous.
	for norm, ids := range portal {
		own := slices.Clone(r.aliases[norm])
		if slices.ContainsFunc(own, func(id string) bool { return !r.ambiguous[pairKey(norm, id)] }) {
			continue
		}
		slices.Sort(ids)
		for _, id := range ids {
			if !slices.Contains(own, id) {
				add(norm, id, len(own) > 0 || len(ids) > 1)
				r.portal[pairKey(norm, id)] = true
			}
		}
	}
	has := map[string]bool{}
	for norm, ids := range r.aliases {
		for _, w := range strings.Fields(norm) {
			for _, id := range ids {
				if k := pairKey(w, id); !has[k] {
					has[k] = true
					r.words[w]++
				}
			}
		}
	}
	return r
}

// weight is how much a word says about which entity is meant: "oil" more
// than "ministry", which many have.
func (r *Registry) weight(word string) float64 {
	return 1 / (1 + math.Log(float64(max(1, r.words[word]))))
}

// Ambiguous reports whether a name is only a generic alias of registry
// entities (no unambiguous alias of any entity has that spelling).
func (r *Registry) Ambiguous(name string) bool {
	if r == nil {
		return false
	}
	found := false
	for _, k := range NameKeys(name) {
		for _, id := range r.aliases[k] {
			if !r.ambiguous[pairKey(k, id)] {
				return false
			}
			found = true
		}
	}
	return found
}

// Known reports whether name, as a whole, is an alias of a registry entity
// that is neither only ambiguous nor a private person or a place. Tagged
// accounts with such names (brands, public figures) stay readable when tags
// are hidden. A place's name doesn't count, because it is often a person's
// too (صلاح الدين, ميسان); nor does a spelling known only from the portal.
func (r *Registry) Known(name string) bool {
	if r == nil {
		return false
	}
	for _, k := range NameKeys(name) {
		for _, id := range r.aliases[k] {
			if r.ambiguous[pairKey(k, id)] || r.portal[pairKey(k, id)] {
				continue
			}
			if e, ok := r.entities[id]; ok && e.Type != "person_private" && e.Type != "place" {
				return true
			}
		}
	}
	return false
}

// NameKeys are the alias keys a name can match: normalised, and with a
// leading clitic removed from its first word.
func NameKeys(name string) []string {
	norm := textnorm.Normalize(name)
	keys := []string{norm}
	if f := strings.Fields(norm); len(f) > 0 {
		if s := textnorm.StripClitic(f[0]); s != "" {
			keys = append(keys, strings.Join(append([]string{s}, f[1:]...), " "))
		}
	}
	return keys
}

// Get returns an entity, following merges.
func (r *Registry) Get(id string) (*Entity, bool) {
	for i := 0; i < 8 && id != ""; i++ {
		if to, ok := r.merged[id]; ok {
			id = to
			continue
		}
		e, ok := r.entities[id]
		return e, ok
	}
	return nil, false
}

// Similar returns up to n entities whose name or aliases resemble name
// (word trigram similarity, a word that few entities have counting more),
// most similar first, as "id: Name / الاسم",
// without those in skip.
func (r *Registry) Similar(name string, n int, skip map[string]bool) []string {
	return r.similar(name, n, 0.3, skip)
}

// Alike is Similar with only those that could well be the same one: half of
// what the words say is.
func (r *Registry) Alike(name string, n int, skip map[string]bool) []string {
	return r.similar(name, n, 0.5, skip)
}

func (r *Registry) similar(name string, n int, floor float64, skip map[string]bool) []string {
	if r == nil {
		return nil
	}
	q := textnorm.Tokens(textnorm.Normalize(name))
	if len(q) == 0 {
		return nil
	}
	all := func(words []string) (sum float64) {
		for _, w := range words {
			sum += r.weight(w)
		}
		return sum
	}
	ofName := all(q)
	best := map[string]float64{}
	for alias, ids := range r.aliases {
		at := strings.Fields(alias)
		score := 0.0
		for _, w := range q {
			m := 0.0
			for _, a := range at {
				m = max(m, textnorm.Similarity(w, a))
			}
			score += m * r.weight(w)
		}
		score /= max(ofName, all(at))
		for _, id := range ids {
			if e, ok := r.Get(id); ok && !skip[e.ID] && score > best[e.ID] {
				best[e.ID] = score
			}
		}
	}
	type hit struct {
		id    string
		score float64
	}
	var hits []hit
	for id, sc := range best {
		if sc >= floor {
			hits = append(hits, hit{id, sc})
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].id < hits[j].id
	})
	var out []string
	for _, h := range hits {
		if len(out) == n {
			break
		}
		e := r.entities[h.id]
		out = append(out, fmt.Sprintf("%s: %s / %s", e.ID, e.Name, e.NameAR))
	}
	return out
}

// Len is the number of entities.
func (r *Registry) Len() int { return len(r.entities) }

// Match is an entity found in a text by one of its aliases. Ambiguous:
// only generic aliases matched (the model decides from the context).
// Tracked: a client tracks it, and it wasn't found only by a spelling from
// the portal.
type Match struct {
	EntityID  string
	Name      string
	Tracked   bool
	Ambiguous bool
}

// Find returns the registry entities whose aliases occur in text, matching
// whole words after normalisation and also after removing a leading Arabic
// clitic (و، ب، ل، ال، بال...) from the alias's first word.
func (r *Registry) Find(text string) []Match {
	if r == nil || len(r.aliases) == 0 {
		return nil
	}
	at := map[string]int{}
	var out []Match
	var by []foundBy
	r.walk(text, func(key string) {
		for _, id := range r.aliases[key] {
			e, ok := r.Get(id)
			if !ok {
				continue
			}
			i, ok := at[e.ID]
			if !ok {
				i = len(out)
				at[e.ID] = i
				out = append(out, Match{EntityID: e.ID, Name: e.Name, Tracked: e.Tracked})
				by = append(by, foundBy{})
			}
			switch sure, portal := !r.ambiguous[pairKey(key, id)], r.portal[pairKey(key, id)]; {
			case sure && portal:
				by[i].portalSure = true
			case sure:
				by[i].ownSure = true
			case !portal:
				by[i].ownGeneric = true
			}
		}
	})
	for i, b := range by {
		// An unambiguous alias anywhere in the text settles it.
		out[i].Ambiguous = !b.ownSure && !b.portalSure
		out[i].Tracked = out[i].Tracked && (b.ownSure || b.ownGeneric && !b.portalSure)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].EntityID < out[j].EntityID })
	return out
}

// Spellings returns by which unambiguous names, normalised, a text names the
// entities that Find finds in it.
func (r *Registry) Spellings(text string) map[string][]string {
	out := map[string][]string{}
	if r == nil || len(r.aliases) == 0 {
		return out
	}
	r.walk(text, func(key string) {
		for _, id := range r.aliases[key] {
			if e, ok := r.Get(id); ok && !r.ambiguous[pairKey(key, id)] && !slices.Contains(out[e.ID], key) {
				out[e.ID] = append(out[e.ID], key)
			}
		}
	})
	return out
}

// walk calls hit with every run of words of a text that could be a name, also
// without its first word's leading clitic.
func (r *Registry) walk(text string, hit func(key string)) {
	r.walkAt(text, func(key string, _, _ int) { hit(key) })
}

// walkAt also says which of the text's words a name takes: from the first up to
// the one after its last.
func (r *Registry) walkAt(text string, hit func(key string, from, to int)) {
	toks := textnorm.Tokens(textnorm.Normalize(text))
	for i := range toks {
		first := []string{toks[i]}
		if s := textnorm.StripClitic(toks[i]); s != "" {
			first = append(first, s)
		}
		for _, f := range first {
			key := f
			for n := 1; n <= r.maxN && i+n <= len(toks); n++ {
				if n > 1 {
					key += " " + toks[i+n-1]
				}
				hit(key, i, i+n)
			}
		}
	}
}

// place is where a name of an entity stands in a text: which of its words it
// takes, whether only that entity has the name (sure), and whether only the
// portal spells it so.
type place struct {
	id           string
	from, to     int
	sure, portal bool
}

func (r *Registry) places(text string) []place {
	var out []place
	r.walkAt(text, func(key string, from, to int) {
		for _, id := range r.aliases[key] {
			if e, ok := r.Get(id); ok {
				out = append(out, place{e.ID, from, to, !r.ambiguous[pairKey(key, id)], r.portal[pairKey(key, id)]})
			}
		}
	})
	return out
}

// within reports whether p is only a part of another entity's longer name.
func (p place) within(all []place) bool {
	return slices.ContainsFunc(all, func(o place) bool {
		return o.id != p.id && o.from <= p.from && o.to >= p.to && o.to-o.from > p.to-p.from
	})
}

// NamedTypes are the types of the entities that Named finds.
var NamedTypes = []string{"person_public", "organization", "media_outlet", "brand"}

// Named returns the entities of NamedTypes that a text names so clearly that
// nobody has to read it: by a name of several words that only they have, and
// that stands there by itself, not as a part of another's longer name. Without
// those that account, the name of the account it is on, has too, and without
// those found only as the portal spells them: what a client follows isn't told
// (docs/runbooks, Tracked names). Each once, by ID.
func (r *Registry) Named(text, account string) []Entity {
	if r == nil || len(r.aliases) == 0 {
		return nil
	}
	all := r.places(text)
	found := map[string]*Entity{}
	for _, p := range all {
		if !p.sure || p.portal || p.to-p.from < 2 || found[p.id] != nil {
			continue
		}
		if e, ok := r.Get(p.id); ok && slices.Contains(NamedTypes, e.Type) && !p.within(all) {
			found[p.id] = e
		}
	}
	if len(found) == 0 {
		return nil
	}
	for _, m := range r.Find(account) {
		delete(found, m.EntityID)
	}
	out := make([]Entity, 0, len(found))
	for _, id := range slices.Sorted(maps.Keys(found)) {
		out = append(out, *found[id])
	}
	return out
}

// Inside returns those of the entities that Spellings finds in a text that
// stand there only as a part of another entity's longer name ("Baghdad" in
// "University of Baghdad").
func (r *Registry) Inside(text string) map[string]bool {
	out := map[string]bool{}
	if r == nil || len(r.aliases) == 0 {
		return out
	}
	all := r.places(text)
	for _, p := range all {
		if !p.sure {
			continue
		}
		part := p.within(all)
		if was, ok := out[p.id]; !ok || was {
			out[p.id] = part
		}
	}
	maps.DeleteFunc(out, func(_ string, part bool) bool { return !part })
	return out
}

// foundBy is what found an entity in a text: aliases of its own, or
// spellings from the portal.
type foundBy struct{ ownSure, ownGeneric, portalSure bool }

// Link resolves a model-reported entity to a registry id: a hinted or
// returned id that exists (following merges), else an exact unambiguous
// alias of its name (a generic name such as "رئيس الوزراء" links only
// through the id the model chose from the context). It returns "" when the
// registry does not know the entity.
func (r *Registry) Link(id, name string) string {
	if r == nil {
		return ""
	}
	if id != "" {
		if e, ok := r.Get(id); ok {
			return e.ID
		}
	}
	for _, k := range NameKeys(name) {
		if ids := r.aliases[k]; len(ids) == 1 && !r.ambiguous[pairKey(k, ids[0])] {
			if e, ok := r.Get(ids[0]); ok {
				return e.ID
			}
		}
	}
	return ""
}

// Seed is the YAML seed of the registry (configs/analysis/entities.seed.yaml).
type Seed struct {
	Entities []SeedEntity `yaml:"entities"`
}

// SeedEntity is one seeded entity with its aliases.
type SeedEntity struct {
	ID           string   `yaml:"id"`
	Name         string   `yaml:"name"`
	NameAR       string   `yaml:"name_ar"`
	Type         string   `yaml:"type"`
	PublicFigure bool     `yaml:"public_figure"`
	Aliases      []string `yaml:"aliases"`
	// Ambiguous lists generic names (they may also be the Arabic name):
	// hints for the model, never a link on their own.
	Ambiguous []string `yaml:"ambiguous"`
}

// LoadSeed reads path, or the embedded seed when path is "".
func LoadSeed(path string) (*Seed, error) {
	var b []byte
	var err error
	if path == "" {
		b, err = configs.FS.ReadFile("analysis/entities.seed.yaml")
	} else {
		b, err = os.ReadFile(path) // #nosec G304 -- operator-named file
	}
	if err != nil {
		return nil, fmt.Errorf("entities: %w", err)
	}
	var s Seed
	if err := yaml.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("entities: %w", err)
	}
	ids := map[string]bool{}
	for _, e := range s.Entities {
		if e.ID == "" || e.Name == "" {
			return nil, fmt.Errorf("entities: entity without id or name: %+v", e)
		}
		if ids[e.ID] {
			return nil, fmt.Errorf("entities: duplicate id %s", e.ID)
		}
		ids[e.ID] = true
		if !validType(e.Type) || e.Type == "person_private" {
			return nil, fmt.Errorf("entities: %s: type %q not allowed", e.ID, e.Type)
		}
	}
	return &s, nil
}

func validType(t string) bool {
	for _, x := range Types {
		if x == t {
			return true
		}
	}
	return false
}
