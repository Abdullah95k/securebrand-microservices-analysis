package pipeline

import (
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// trialFields are what two readings of a text are compared by.
var trialFields = []struct {
	name string
	of   func(*core.Result) string
}{
	{"topics", func(r *core.Result) string { return joined(r.Topics) }},
	{"topics' areas", func(r *core.Result) string {
		areas := make([]string, len(r.Topics))
		for i, id := range r.Topics {
			areas[i], _, _ = strings.Cut(id, ".")
		}
		return joined(areas)
	}},
	{"a topic proposed", func(r *core.Result) string { return yes(len(r.NewTopics) > 0) }},
	{"mood", func(r *core.Result) string { return r.Sentiment }},
	{"names", func(r *core.Result) string {
		names := make([]string, len(r.Entities))
		for i, e := range r.Entities {
			if names[i] = e.ID; e.ID == "" {
				names[i] = textnorm.Normalize(e.Name)
			}
		}
		return joined(names)
	}},
	{"intent", func(r *core.Result) string { return r.Intent }},
	{"emotion", func(r *core.Result) string { return r.Emotion }},
	{"toxicity", func(r *core.Result) string { return r.Toxicity }},
	{"language", func(r *core.Result) string { return r.Lang + "/" + r.Dialect }},
}

func yes(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// joined is a list as a set, in one string.
func joined(xs []string) string {
	set := map[string]bool{}
	for _, x := range xs {
		set[x] = true
	}
	return strings.Join(slices.Sorted(maps.Keys(set)), "\x00")
}

// FieldDiff says how often a field differs, in shares of the texts: Noise
// between two readings the usual way, Way between one the other way and those
// two (their mean).
type FieldDiff struct {
	Field      string
	Texts      int
	Noise, Way float64
	// Margin is two standard errors of Way-Noise, counted by requests: texts
	// read together aren't independent.
	Margin float64
}

// Above reports whether the other way differs more than two equal readings
// do, beyond what chance explains.
func (d FieldDiff) Above() bool { return d.Way-d.Noise > d.Margin && d.Way > d.Noise }

// TrialDiffs compares reading w of each text with its first two, which were
// asked the usual way. A text without a usable answer in one of the three is
// left out.
func TrialDiffs(texts []TrialText, w int) []FieldDiff {
	out := make([]FieldDiff, len(trialFields))
	for f, field := range trialFields {
		d := FieldDiff{Field: field.name}
		differs := func(a, b *core.Result) float64 {
			if field.of(a) != field.of(b) {
				return 1
			}
			return 0
		}
		more := map[int][]float64{} // by request
		var noise, way float64
		for _, t := range texts {
			a, b, c := t.Results[0], t.Results[1], t.Results[w]
			if a == nil || b == nil || c == nil {
				continue
			}
			n, o := differs(a, b), (differs(a, c)+differs(b, c))/2
			d.Texts++
			noise, way = noise+n, way+o
			more[t.Request] = append(more[t.Request], o-n)
		}
		if d.Texts > 0 {
			d.Noise, d.Way = noise/float64(d.Texts), way/float64(d.Texts)
			d.Margin = 2 * clusterError(more, d.Way-d.Noise, d.Texts)
		}
		out[f] = d
	}
	return out
}

// clusterError is the standard error of a mean over n values that come in
// groups.
func clusterError(groups map[int][]float64, mean float64, n int) float64 {
	g := float64(len(groups))
	if g < 2 {
		return math.Inf(1) // one request says nothing about chance
	}
	var sum float64
	for _, vs := range groups {
		var off float64
		for _, v := range vs {
			off += v - mean
		}
		sum += off * off
	}
	return math.Sqrt(sum*g/(g-1)) / float64(n)
}
