package location

import (
	"sort"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
)

// Signal is the observations of one kind for one country, as published: how
// many there were, and their share of the stated weight (0 when they did not
// count, such as a flag another signal contradicts).
type Signal struct {
	Kind        analysisv1.LocationSignalKind
	Country     string
	Subdivision string // when its observations agree on one
	Count       int
	Weight      float64
}

// Result is where an account is from, by what it states.
type Result struct {
	Basis       analysisv1.LocationBasis // STATED or UNKNOWN
	Country     string
	Subdivision string
	City        string
	Confidence  float64
	Signals     []Signal
}

// weight is how much one observation counts (docs/master/location-plan.md,
// first weights, to be tuned on what we see).
func weight(o Observation) float64 {
	switch o.Kind {
	case kindStatedCountry, kindContactAddress, kindStatedLocation:
		return 1.0
	case kindBio:
		if o.FlagLike {
			return 0.6
		}
		return 0.8
	case kindName:
		if o.FlagLike {
			return 0.5
		}
		return 0.7
	case kindPhoneCode:
		if o.FlagLike {
			return 0.6
		}
		return 0.8
	case kindWebDomain:
		return 0.6
	}
	return 0
}

// maxConfidence is the confidence when every stated signal agrees and they
// weigh at least 1 together.
const maxConfidence = 0.95

type groupKey struct {
	kind    analysisv1.LocationSignalKind
	country string
}

// Decide turns stated observations into a location.
//
//   - A flag-like observation counts only when no other stated observation
//     points elsewhere, and a Palestinian one only when another stated
//     observation also says Palestine (a 🇵🇸 is widely shown in solidarity).
//   - Each kind counts once per country, with its heaviest observation; the
//     country is the one with the most weight. A tie gives unknown.
//   - The subdivision and the city are the heaviest among that country's
//     observations; a tie gives none.
//   - Confidence = 0.95 × min(1, the country's weight) × its share of all
//     the weight that counted.
func Decide(obs []Observation) Result {
	firm := map[string]bool{} // countries of observations that aren't flag-like
	for _, o := range obs {
		if !o.FlagLike {
			firm[o.Country] = true
		}
	}
	counts := func(o Observation) bool {
		if !o.FlagLike {
			return true
		}
		for c := range firm {
			if c != o.Country {
				return false
			}
		}
		return o.Country != "PS" || firm["PS"]
	}

	type group struct {
		Signal
		weight float64 // the heaviest observation that counted
		subs   map[string]bool
	}
	groups := map[groupKey]*group{}
	var order []groupKey
	for _, o := range obs {
		k := groupKey{o.Kind, o.Country}
		g, ok := groups[k]
		if !ok {
			g = &group{Signal: Signal{Kind: o.Kind, Country: o.Country}, subs: map[string]bool{}}
			groups[k] = g
			order = append(order, k)
		}
		g.Count++
		if o.Subdivision != "" {
			g.subs[o.Subdivision] = true
		}
		if w := weight(o); counts(o) && w > g.weight {
			g.weight = w
		}
	}

	byCountry := map[string]float64{}
	var total float64
	for _, k := range order {
		g := groups[k]
		byCountry[k.country] += g.weight
		total += g.weight
	}
	res := Result{Basis: analysisv1.LocationBasis_LOCATION_BASIS_UNKNOWN}
	if top, ok := heaviest(byCountry); ok {
		res.Basis = analysisv1.LocationBasis_LOCATION_BASIS_STATED
		res.Country = top
		w := byCountry[top]
		res.Confidence = maxConfidence * min(1, w) * w / total
		res.Subdivision, res.City = place(obs, top, counts)
	}

	for _, k := range order {
		g := groups[k]
		s := g.Signal
		if len(g.subs) == 1 {
			for sub := range g.subs {
				s.Subdivision = sub
			}
		}
		if total > 0 {
			s.Weight = g.weight / total
		}
		res.Signals = append(res.Signals, s)
	}
	sort.SliceStable(res.Signals, func(i, j int) bool {
		a, b := res.Signals[i], res.Signals[j]
		if a.Weight != b.Weight {
			return a.Weight > b.Weight
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.Country < b.Country
	})
	return res
}

// place picks the subdivision, then the city within it, from the country's
// observations that counted: the most weight, each kind counting once.
func place(obs []Observation, country string, counts func(Observation) bool) (sub, city string) {
	subW := map[string]map[analysisv1.LocationSignalKind]float64{}
	for _, o := range obs {
		if o.Country != country || o.Subdivision == "" || !counts(o) {
			continue
		}
		addMax(subW, o.Subdivision, o)
	}
	sub, ok := heaviest(sum(subW))
	if !ok {
		return "", ""
	}
	cityW := map[string]map[analysisv1.LocationSignalKind]float64{}
	for _, o := range obs {
		if o.Country != country || o.Subdivision != sub || o.City == "" || !counts(o) {
			continue
		}
		addMax(cityW, o.City, o)
	}
	city, _ = heaviest(sum(cityW))
	return sub, city
}

func addMax(m map[string]map[analysisv1.LocationSignalKind]float64, key string, o Observation) {
	if m[key] == nil {
		m[key] = map[analysisv1.LocationSignalKind]float64{}
	}
	if w := weight(o); w > m[key][o.Kind] {
		m[key][o.Kind] = w
	}
}

func sum(m map[string]map[analysisv1.LocationSignalKind]float64) map[string]float64 {
	out := make(map[string]float64, len(m))
	for k, byKind := range m {
		for _, w := range byKind {
			out[k] += w
		}
	}
	return out
}

// heaviest returns the key with the most weight, or false when there is
// none or two share the top.
func heaviest(m map[string]float64) (string, bool) {
	var top string
	var best float64
	tie := false
	for k, w := range m {
		switch {
		case w <= 0:
		case w > best+1e-9:
			top, best, tie = k, w, false
		case w > best-1e-9:
			tie = true
		}
	}
	return top, top != "" && !tie
}
