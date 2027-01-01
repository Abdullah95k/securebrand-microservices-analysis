// Package location works out where an account is from (owner D-101,
// docs/master/location-plan.md). This part reads what an account states
// about itself: its country fields, its location and contact addresses, the
// places, country names, nationality words and flags in its bio and name,
// its phone numbers' calling codes and its web domains. Decide turns those
// observations into a stated country, subdivision and city with a
// confidence, or unknown.
//
// Nothing here keeps the text it reads: an observation is a kind, a country
// and, for Iraq, a governorate and city from the places list.
package location

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"
	"gopkg.in/yaml.v3"

	"github.com/abdullah95k/securebrand-microservices-analysis/configs"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// role is what an alias names.
type role uint8

const (
	rolePlace       role = iota // a governorate, city or district in Iraq
	roleCountry                 // a country's name
	roleNationality             // a nationality word: counts like a flag
)

// target is one alias in the index: what it names and how it may match.
type target struct {
	country, sub, city string
	role               role
	// cue: the alias counts only after a cue word or an attached ب, or in
	// an address.
	cue bool
	// trade: a word of business beside it (tradeWords) is a cue too.
	trade bool
	// added: no person has checked the alias yet (a + before it).
	added bool
	// abroad: a large city abroad, which stands for its country.
	abroad bool
	// article: the alias starts with ال, so the text must carry it (alone
	// or inside an attached clitic such as بال or لل): "هند" (a name) is
	// not "الهند" (India).
	article bool
	// rest are the alias's tokens after the first, matched exactly.
	rest []string
}

// Lists holds the places list, the country names and the domain lists.
// It is read-only after Load and safe for concurrent use.
type Lists struct {
	index     map[string][]*target // by the first token, without ال when article
	countries map[string]bool      // ISO 3166-1 alpha-2 codes
	// fullNames maps a whole normalised country name to its code, for the
	// platform's stated_country field.
	fullNames      map[string]string
	cities         map[string]*target // large cities abroad, by their whole names
	onlyCued       map[string]bool    // countries' and their cities' names that need a cue
	genericDomains map[string]bool
	linkServices   map[string]bool
	governorates   map[string]string // English names by code
	capitals       map[string]string // each governorate's first city
}

type placesFile struct {
	Governorates []struct {
		Code               string   `yaml:"code"`
		Name               string   `yaml:"name"`
		Governorate        []string `yaml:"governorate"`
		CuesForGovernorate bool     `yaml:"cues_for_governorate"`
		Cities             []struct {
			City  string   `yaml:"city"`
			Names []string `yaml:"names"`
			Cue   []string `yaml:"cue"`
			Trade []string `yaml:"trade"`
		} `yaml:"cities"`
	} `yaml:"governorates"`
}

type countriesFile struct {
	Countries map[string]struct {
		Names       []string `yaml:"names"`
		Nationality []string `yaml:"nationality"`
		Cities      []string `yaml:"cities"`
	} `yaml:"countries"`
	Cue            []string `yaml:"cue"`
	Never          []string `yaml:"never"`
	NotCountries   []string `yaml:"not_countries"`
	GenericDomains []string `yaml:"generic_domains"`
	LinkServices   []string `yaml:"link_services"`
}

var (
	defaultOnce  sync.Once
	defaultLists *Lists
	defaultErr   error
)

// Default returns the lists built from the embedded configs, loaded once.
func Default() (*Lists, error) {
	defaultOnce.Do(func() {
		pl, err := configs.FS.ReadFile("analysis/places.yaml")
		if err != nil {
			defaultErr = err
			return
		}
		co, err := configs.FS.ReadFile("analysis/countries.yaml")
		if err != nil {
			defaultErr = err
			return
		}
		defaultLists, defaultErr = Load(pl, co)
	})
	return defaultLists, defaultErr
}

// Load builds the lists from the places and countries files, adding the
// country names Go's x/text gives in English and Arabic. It fails when one
// alias would name two different places.
func Load(placesYAML, countriesYAML []byte) (*Lists, error) {
	var pf placesFile
	if err := yaml.Unmarshal(placesYAML, &pf); err != nil {
		return nil, fmt.Errorf("location: places: %w", err)
	}
	var cf countriesFile
	if err := yaml.Unmarshal(countriesYAML, &cf); err != nil {
		return nil, fmt.Errorf("location: countries: %w", err)
	}
	l := &Lists{
		index:          map[string][]*target{},
		countries:      map[string]bool{},
		fullNames:      map[string]string{},
		cities:         map[string]*target{},
		onlyCued:       set(cf.Cue, textnorm.Normalize),
		genericDomains: set(cf.GenericDomains, strings.ToLower),
		linkServices:   set(cf.LinkServices, strings.ToLower),
		governorates:   map[string]string{},
		capitals:       map[string]string{},
	}
	notCountries := set(cf.NotCountries, strings.ToUpper)
	for a := 'A'; a <= 'Z'; a++ {
		for b := 'A'; b <= 'Z'; b++ {
			code := string([]rune{a, b})
			r, err := language.ParseRegion(code)
			if err != nil || !r.IsCountry() || r.Canonicalize().String() != code || notCountries[code] {
				continue
			}
			l.countries[code] = true
		}
	}
	cues := l.onlyCued
	never := set(cf.Never, textnorm.Normalize)

	b := builder{l: l, seen: map[string]*target{}}
	for _, g := range pf.Governorates {
		if !strings.HasPrefix(g.Code, "IQ-") || g.Name == "" {
			return nil, fmt.Errorf("location: places: bad governorate %q %q", g.Code, g.Name)
		}
		l.governorates[g.Code] = g.Name
		for _, n := range g.Governorate {
			n, added := strings.CutPrefix(n, "+")
			b.add(n, target{country: "IQ", sub: g.Code, role: rolePlace, cue: g.CuesForGovernorate, added: added})
		}
		for _, c := range g.Cities {
			if c.City == "" {
				return nil, fmt.Errorf("location: places: %s: a city without its name", g.Code)
			}
			if l.capitals[g.Code] == "" {
				l.capitals[g.Code] = c.City
			}
			cue := set(c.Cue, textnorm.Normalize)
			names := set(c.Names, textnorm.Normalize)
			for n := range cue {
				if !names[n] {
					return nil, fmt.Errorf("location: places: %s: cue %q is not one of its names", c.City, n)
				}
			}
			trade := set(c.Trade, textnorm.Normalize)
			for n := range trade {
				if !cue[n] {
					return nil, fmt.Errorf("location: places: %s: trade %q is not one of its cues", c.City, n)
				}
			}
			for _, n := range c.Names {
				n, added := strings.CutPrefix(n, "+")
				nn := textnorm.Normalize(n)
				b.add(n, target{country: "IQ", sub: g.Code, city: c.City, role: rolePlace, cue: cue[nn], trade: trade[nn], added: added})
			}
		}
	}
	codes := make([]string, 0, len(l.countries))
	for c := range l.countries {
		codes = append(codes, c)
	}
	sort.Strings(codes)
	for _, code := range codes {
		r := language.MustParseRegion(code)
		names := []string{display.English.Regions().Name(r), display.Arabic.Regions().Name(r)}
		if extra, ok := cf.Countries[code]; ok {
			names = append(names, extra.Names...)
		}
		for _, n := range names {
			nn := textnorm.Normalize(n)
			if nn == "" || never[nn] {
				continue
			}
			if _, dup := l.fullNames[nn]; !dup {
				l.fullNames[nn] = code
			}
			b.add(n, target{country: code, role: roleCountry, cue: cues[nn]})
		}
		if extra, ok := cf.Countries[code]; ok {
			for _, n := range extra.Cities {
				n, added := strings.CutPrefix(n, "+")
				t := target{country: code, role: roleCountry, cue: true, abroad: true, added: added}
				b.add(n, t)
				l.cities[textnorm.Normalize(n)] = &t
			}
			for _, n := range extra.Nationality {
				nn := textnorm.Normalize(n)
				if nn == "" || never[nn] {
					continue
				}
				b.add(n, target{country: code, role: roleNationality, cue: cues[nn]})
			}
		}
	}
	for code := range cf.Countries {
		if !l.countries[code] {
			return nil, fmt.Errorf("location: countries: %q is not a country", code)
		}
	}
	if len(b.conflicts) > 0 {
		sort.Strings(b.conflicts)
		return nil, fmt.Errorf("location: aliases naming two places: %s", strings.Join(b.conflicts, "; "))
	}
	return l, nil
}

// builder adds aliases to the index, merging repeats.
type builder struct {
	l         *Lists
	seen      map[string]*target // by the whole normalised alias
	conflicts []string
}

func (b *builder) add(alias string, t target) {
	norm := textnorm.Normalize(alias)
	toks := textnorm.Tokens(norm)
	if len(toks) == 0 {
		return
	}
	if old, ok := b.seen[norm]; ok {
		switch {
		case old.country != t.country:
			b.conflicts = append(b.conflicts, fmt.Sprintf("%q: %s and %s", alias, old.country, t.country))
		case old.role == rolePlace && t.role == rolePlace && old.sub != t.sub:
			b.conflicts = append(b.conflicts, fmt.Sprintf("%q: %s and %s", alias, old.sub, t.sub))
		case old.role == rolePlace && t.role == rolePlace && old.city != t.city:
			// One name for two places of one governorate: the first listed.
		case old.role != t.role:
			// "saudi" is both a name and a nationality: the weaker reading.
			if t.role == roleNationality {
				old.role = roleNationality
			}
		}
		old.cue, old.added = old.cue || t.cue, old.added && t.added
		return
	}
	first := toks[0]
	if rest, ok := strings.CutPrefix(first, "ال"); ok && len([]rune(rest)) >= 2 {
		t.article = true
		first = rest
	}
	t.rest = toks[1:]
	nt := t
	b.seen[norm] = &nt
	b.l.index[first] = append(b.l.index[first], &nt)
}

// CountryKnown: the platform's own country field says a country, by its code
// or by its whole name in English or Arabic.
func (l *Lists) CountryKnown(p Profile) bool { return l.statedCountry(p) != "" }

func (l *Lists) statedCountry(p Profile) string {
	if c := strings.ToUpper(strings.TrimSpace(p.StatedCountryCode)); l.countries[c] {
		return c
	}
	return l.fullNames[textnorm.Normalize(p.StatedCountry)]
}

// IsCountry reports whether code is an ISO 3166-1 alpha-2 country code.
func (l *Lists) IsCountry(code string) bool { return l.countries[code] }

func set(xs []string, f func(string) string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		if k := f(x); k != "" {
			m[k] = true
		}
	}
	return m
}
