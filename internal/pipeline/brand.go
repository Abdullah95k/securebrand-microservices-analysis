package pipeline

import (
	"strings"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// brandKeywords finds, in a comment, the owner's keywords tied to a client
// brand and their published variants (owner D-093: a comment that names a
// client brand is always read). A keyword is tied to a tracked registry
// entity (own brand, competitor or watch list) when its group is that
// entity's ID ("zain-iraq") or its spelling is one of that entity's names,
// not an ambiguous one. The platform keeps no keyword-to-brand map; this
// is the tie (the master, 20 Dec). A variant marked ambiguous (also a
// common word) never counts.
type brandKeywords struct {
	reg *entities.Registry
	// keywords counts the keywords tied to a brand (never logged).
	keywords int
}

// newBrandKeywords builds the matcher from the listed keywords and their
// current variants (store.CandidateKeywords) against the registry.
func newBrandKeywords(terms []store.KeywordTerm, reg *entities.Registry) *brandKeywords {
	b := &brandKeywords{}
	if reg == nil {
		return b
	}
	tied := map[string]bool{}
	var ents []entities.Entity
	for _, t := range terms {
		if t.VariantID != "" || tied[t.KeywordID] {
			continue
		}
		if brandOf(t, reg) {
			tied[t.KeywordID] = true
			ents = append(ents, entities.Entity{ID: t.KeywordID, Name: t.Spelling})
		}
	}
	var aliases []entities.Alias
	for _, t := range terms {
		if t.VariantID != "" && !t.Ambiguous && tied[t.KeywordID] {
			aliases = append(aliases, entities.Alias{Alias: t.Spelling, EntityID: t.KeywordID})
		}
	}
	b.keywords = len(ents)
	if len(ents) > 0 {
		b.reg = entities.New(ents, aliases, nil)
	}
	return b
}

// brandOf reports whether a listed keyword is tied to a tracked entity:
// by its group (the keyword ID's first part), else by its spelling.
func brandOf(t store.KeywordTerm, reg *entities.Registry) bool {
	if group, _, ok := strings.Cut(t.KeywordID, ":"); ok && group != "" {
		if e, ok := reg.Get(group); ok && e.Tracked {
			return true
		}
	}
	for _, m := range reg.Find(t.Spelling) {
		if m.Tracked && !m.Ambiguous {
			return true
		}
	}
	return false
}

// hit reports whether text names a brand keyword or one of its variants.
func (b *brandKeywords) hit(text string) bool {
	if b == nil || b.reg == nil || strings.TrimSpace(text) == "" {
		return false
	}
	for _, m := range b.reg.Find(text) {
		if !m.Ambiguous {
			return true
		}
	}
	return false
}

// SetBrandKeywords swaps in the keywords tied to a brand, resolved against
// the current registry snapshot, and returns how many are (never the
// keywords themselves: the owner's list is not logged).
func (p *Pipeline) SetBrandKeywords(terms []store.KeywordTerm) int {
	b := newBrandKeywords(terms, p.Entities())
	p.brand.Store(b)
	return b.keywords
}
