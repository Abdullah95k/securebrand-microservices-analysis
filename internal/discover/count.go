package discover

import (
	"hash/fnv"
	"sort"
	"strings"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// Keyword is one of the owner's keywords or one of its current variants,
// with its group.
type Keyword struct {
	// ID is the listed keyword's ID (a variant carries its keyword's).
	ID       string
	Group    string
	Spelling string
	// Variant: a variant, not the listed keyword; Ambiguous: a variant that
	// is also a common word, which never matches on its own.
	Variant, Ambiguous bool
}

// Matcher tells which keyword groups an item is matched to: a group's
// keyword or one of its unambiguous variants in the text (the matcher of
// the D-093 brand reason), or a mention of the tracked entity whose ID is
// the group. It also finds recently approved entities in matched items,
// and knows the owner's terms, which are never candidates.
type Matcher struct {
	keywords *entities.Registry
	group    map[string]string // keyword ID -> group
	recent   *entities.Registry
	own      map[string]bool // keys of the owner's keywords and variants
	groups   []string
}

// NewMatcher builds the matcher from the owner's keywords and their
// variants, and the entities approved lately with their aliases.
func NewMatcher(kws []Keyword, recent []entities.Entity, aliases []entities.Alias) *Matcher {
	m := &Matcher{group: map[string]string{}, own: map[string]bool{}}
	var ents []entities.Entity
	var vars []entities.Alias
	groups := map[string]bool{}
	for _, k := range kws {
		m.own[PhraseKey(k.Spelling)] = true
		if hk := HashtagKey(k.Spelling); hk != "" {
			m.own[hk] = true
		}
		if k.Variant {
			if !k.Ambiguous {
				vars = append(vars, entities.Alias{Alias: k.Spelling, EntityID: k.ID})
			}
			continue
		}
		if _, ok := m.group[k.ID]; ok {
			continue
		}
		m.group[k.ID] = k.Group
		groups[k.Group] = true
		ents = append(ents, entities.Entity{ID: k.ID, Name: k.Spelling})
	}
	for g := range groups {
		m.groups = append(m.groups, g)
	}
	sort.Strings(m.groups)
	if len(ents) > 0 {
		m.keywords = entities.New(ents, vars, nil)
	}
	if len(recent) > 0 {
		m.recent = entities.New(recent, aliases, nil)
	}
	return m
}

// Groups lists the keyword groups (sorted).
func (m *Matcher) Groups() []string { return m.groups }

// Match returns the groups an item is matched to (sorted): by its text,
// and by the groups it mentions (mentioned: tracked entities of its
// current analysis whose ID is a group).
func (m *Matcher) Match(text string, mentioned []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, g := range mentioned {
		if !seen[g] {
			seen[g] = true
			out = append(out, g)
		}
	}
	if m.keywords != nil && strings.TrimSpace(text) != "" {
		for _, hit := range m.keywords.Find(text) {
			if g := m.group[hit.EntityID]; !hit.Ambiguous && g != "" && !seen[g] {
				seen[g] = true
				out = append(out, g)
			}
		}
	}
	sort.Strings(out)
	return out
}

// Recent returns the recently approved entities a text names (no
// ambiguous name alone).
func (m *Matcher) Recent(text string) []entities.Match {
	if m.recent == nil {
		return nil
	}
	var out []entities.Match
	for _, hit := range m.recent.Find(text) {
		if !hit.Ambiguous {
			out = append(out, hit)
		}
	}
	return out
}

// Own reports whether a term key is one of the owner's keywords or their
// variants.
func (m *Matcher) Own(key string) bool { return m.own[key] }

// HoldsOwn reports whether a phrase holds one of the owner's keywords or
// their variants as whole words: a search for the keyword already finds
// it, so it adds nothing.
func (m *Matcher) HoldsOwn(phrase string) bool {
	toks := strings.Fields(phrase)
	for i := range toks {
		for j := i + 1; j <= len(toks); j++ {
			if m.own[strings.Join(toks[i:j], " ")] {
				return true
			}
		}
	}
	return false
}

// Item is what the count reads of one stored item.
type Item struct {
	Text     string
	Hashtags []string
	// Remove: spans of the text naming tagged accounts (left out).
	Remove []textnorm.Span
	// Author: the pseudonymous author key (nil when unknown); Source: the
	// account or page.
	Author []byte
	Source string
	// Mentioned: groups whose tracked entity the item's analysis mentions.
	Mentioned []string
}

const (
	maxAuthors = 8 // distinct authors counted per term and day
	maxSources = 4
)

type termKey struct{ grp, kind, term string }

type tally struct {
	items       int32
	nAuth, nSrc uint8
	auth        [maxAuthors]uint32
	src         [maxSources]uint32
	spelling    string
	entity      string
}

func (t *tally) addAuthor(h uint32) {
	for i := 0; i < int(t.nAuth); i++ {
		if t.auth[i] == h {
			return
		}
	}
	if t.nAuth < maxAuthors {
		t.auth[t.nAuth] = h
		t.nAuth++
	}
}

func (t *tally) addSource(h uint32) {
	for i := 0; i < int(t.nSrc); i++ {
		if t.src[i] == h {
			return
		}
	}
	if t.nSrc < maxSources {
		t.src[t.nSrc] = h
		t.nSrc++
	}
}

func hash32(b []byte) uint32 {
	h := fnv.New32a()
	_, _ = h.Write(b)
	return h.Sum32()
}

// Day counts one day's items: every item, the matched ones per group, and
// each term's items, authors and sources in each group's matched items.
type Day struct {
	Items, Matched int
	Groups         map[string]int
	terms          map[termKey]*tally
	// MaxTerms bounds the terms held: past it, those seen once so far are
	// dropped (Pruned counts how many times).
	MaxTerms int
	MaxWords int
	Pruned   int
}

// NewDay starts a day's count.
func NewDay(maxWords, maxTerms int) *Day {
	return &Day{Groups: map[string]int{}, terms: map[termKey]*tally{}, MaxWords: maxWords, MaxTerms: maxTerms}
}

// itemTerms returns a matched item's terms (Extract), and the names of
// the recently approved entities it holds: an entity's term is its name's
// key, mapped to its ID.
func itemTerms(it Item, m *Matcher, maxWords int) ([]Term, map[string]string) {
	terms := Extract(it.Text, it.Hashtags, it.Remove, maxWords)
	entityOf := map[string]string{}
	for _, e := range m.Recent(textnorm.MaskSpans(it.Text, it.Remove, " ", nil)) {
		if key := PhraseKey(e.Name); key != "" && entityOf[key] == "" {
			entityOf[key] = e.EntityID
			terms = append(terms, Term{Kind: KindEntity, Key: key, Spelling: e.Name})
		}
	}
	return terms, entityOf
}

// Add counts one item.
func (d *Day) Add(it Item, m *Matcher) {
	d.Items++
	groups := m.Match(it.Text, it.Mentioned)
	if len(groups) == 0 {
		return
	}
	d.Matched++
	terms, entityOf := itemTerms(it, m, d.MaxWords)
	var auth uint32
	if len(it.Author) > 0 {
		auth = hash32(it.Author)
	}
	src := hash32([]byte(it.Source))
	for _, g := range groups {
		d.Groups[g]++
		for _, t := range terms {
			k := termKey{g, t.Kind, t.Key}
			tl := d.terms[k]
			if tl == nil {
				tl = &tally{spelling: t.Spelling}
				if t.Kind == KindEntity {
					tl.entity = entityOf[t.Key]
				}
				d.terms[k] = tl
			}
			tl.items++
			if auth != 0 {
				tl.addAuthor(auth)
			}
			if it.Source != "" {
				tl.addSource(src)
			}
		}
	}
	if d.MaxTerms > 0 && len(d.terms) > d.MaxTerms {
		d.prune()
	}
}

// prune drops the terms with the fewest items until a fifth of the room
// is free.
func (d *Day) prune() {
	d.Pruned++
	for floor := int32(1); len(d.terms) > d.MaxTerms*4/5; floor++ {
		for k, t := range d.terms {
			if t.items <= floor && k.kind != KindEntity {
				delete(d.terms, k)
			}
		}
		if floor > 1<<20 {
			return
		}
	}
}

// Row is one kept term of a group on the day.
type Row struct {
	Group, Kind, Term string
	Items             int
	Authors, Sources  int
	Spelling          string
	EntityID          string
}

// Rows returns the terms kept per group: at least minItems items (an
// entity's name: any), the most items first, at most maxPerGroup
// hashtags and phrases per group.
func (d *Day) Rows(minItems, maxPerGroup int) []Row {
	by := map[string][]Row{}
	for k, t := range d.terms {
		if k.kind != KindEntity && int(t.items) < minItems {
			continue
		}
		by[k.grp] = append(by[k.grp], Row{Group: k.grp, Kind: k.kind, Term: k.term, Items: int(t.items),
			Authors: int(t.nAuth), Sources: int(t.nSrc), Spelling: t.spelling, EntityID: t.entity})
	}
	var out []Row
	groups := make([]string, 0, len(by))
	for g := range by {
		groups = append(groups, g)
	}
	sort.Strings(groups)
	for _, g := range groups {
		rows := by[g]
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].Items != rows[j].Items {
				return rows[i].Items > rows[j].Items
			}
			return rows[i].Kind+rows[i].Term < rows[j].Kind+rows[j].Term
		})
		n := 0
		for _, r := range rows {
			if r.Kind != KindEntity {
				if n == maxPerGroup {
					continue
				}
				n++
			}
			out = append(out, r)
		}
	}
	return out
}

// Background counts, among all the day's items, the items holding each
// of a set of terms (hashtag and phrase keys).
type Background struct {
	Items    int
	Terms    map[string]int
	MaxWords int
}

// NewBackground starts the count for the given term keys.
func NewBackground(keys []string, maxWords int) *Background {
	b := &Background{Terms: make(map[string]int, len(keys)), MaxWords: maxWords}
	for _, k := range keys {
		b.Terms[k] = 0
	}
	return b
}

// Add counts one item.
func (b *Background) Add(it Item) {
	b.Items++
	for _, t := range Extract(it.Text, it.Hashtags, it.Remove, b.MaxWords) {
		if n, ok := b.Terms[t.Key]; ok {
			b.Terms[t.Key] = n + 1
		}
	}
}
