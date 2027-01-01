package pipeline

import (
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// trialFields are what two readings of a text are compared by: they differ
// when what they gave isn't the same.
var trialFields = []struct {
	name string
	of   func(*core.Result) string
}{
	{"topics", topics},
	{noTopic, topics},
	{"topics' areas", areas},
	{noArea, areas},
	{"a topic proposed", func(r *core.Result) string { return yes(len(r.NewTopics) > 0) }},
	{"mood", func(r *core.Result) string { return r.Sentiment }},
	{"names", func(r *core.Result) string { return joined(nameKeys(r)) }},
	{"names on our list", func(r *core.Result) string { return joined(knownNames(r)) }},
	{"flags", flags},
	{"intent", func(r *core.Result) string { return r.Intent }},
	{"emotion", func(r *core.Result) string { return r.Emotion }},
	{"toxicity", func(r *core.Result) string { return r.Toxicity }},
	{"language", func(r *core.Result) string { return r.Lang + "/" + r.Dialect }},
}

// Of these two fields, two readings differ only when they share nothing: one
// topic more or less makes the lists differ, not what the text is about.
const (
	noTopic = "no topic in common"
	noArea  = "no area in common"
)

// flags are an answer's signals, its kind of advertising and its possible
// breaches, as one set.
func flags(r *core.Result) string {
	fs := slices.Clone(r.Legal)
	for _, f := range []struct {
		name string
		on   bool
	}{{"hate", r.Hate}, {"threat", r.Threat}, {"harassment", r.Harassment}, {"spam", r.Spam}, {"sarcasm", r.Sarcasm}, {"urgent", r.Urgent},
		{"ad " + r.AdType, r.AdType != ""}} {
		if f.on {
			fs = append(fs, f.name)
		}
	}
	return joined(fs)
}

func topics(r *core.Result) string { return joined(r.Topics) }

func areas(r *core.Result) string {
	out := make([]string, len(r.Topics))
	for i, id := range r.Topics {
		out[i], _, _ = strings.Cut(id, ".")
	}
	return joined(out)
}

// apart reports whether two joined lists share nothing; two empty ones are
// the same.
func apart(a, b string) bool {
	in := strings.Split(b, sep)
	return !slices.ContainsFunc(strings.Split(a, sep), func(x string) bool { return slices.Contains(in, x) })
}

func yes(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

const sep = "\x00"

// joined is a list as a set, in one string.
func joined(xs []string) string {
	set := map[string]bool{}
	for _, x := range xs {
		set[x] = true
	}
	return strings.Join(slices.Sorted(maps.Keys(set)), sep)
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
			x, y := field.of(a), field.of(b)
			if x == y || (field.name == noTopic || field.name == noArea) && !apart(x, y) {
				return 0
			}
			return 1
		}
		more := map[int][]float64{} // by the way's request: a packed one holds several of today's
		var noise, way float64
		for _, t := range texts {
			a, b, c := t.Results[0], t.Results[1], t.Results[w]
			if a == nil || b == nil || c == nil {
				continue
			}
			n, o := differs(a, b), (differs(a, c)+differs(b, c))/2
			d.Texts++
			noise, way = noise+n, way+o
			more[t.Requests[w]] = append(more[t.Requests[w]], o-n)
		}
		if d.Texts > 0 {
			d.Noise, d.Way = noise/float64(d.Texts), way/float64(d.Texts)
			d.Margin = 2 * clusterError(more, d.Way-d.Noise, d.Texts)
		}
		out[f] = d
	}
	return out
}

// decisive are the fields a way of asking is judged by; the others are printed
// beside them.
var decisive = []string{"topics", noTopic, "mood", "names on our list", "flags"}

// Decides reports whether the field is one that a way is judged by.
func (d FieldDiff) Decides() bool { return slices.Contains(decisive, d.Field) }

// Unread is how many of the texts reading w has no answer for.
func Unread(texts []TrialText, w int) (n int) {
	for _, t := range texts {
		if t.Results[w] == nil {
			n++
		}
	}
	return n
}

// Found counts what reading w of the texts gave, of those that every reading
// has an answer for: a way that stops giving something agrees with today's on
// every text that has none of it.
func Found(texts []TrialText, w int) []Finding {
	pairs := make([]TrialPair, 0, len(texts))
	for _, t := range texts {
		if !slices.Contains(t.Results, nil) {
			pairs = append(pairs, TrialPair{Today: t.Results[w], Other: t.Results[w]})
		}
	}
	return slices.Concat(Moods(pairs), Given(pairs), Findings(pairs))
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
