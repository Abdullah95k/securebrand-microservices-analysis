package pipeline

import (
	"slices"
	"strings"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// TrialPair is one text read by today's model and by another one, or by
// today's again.
type TrialPair struct {
	// Request: texts read together aren't independent.
	Request      int
	Today, Other *core.Result
}

// Agreement is how often two readings say the same about one thing.
type Agreement struct {
	Field string
	// Texts is how many the question applies to.
	Texts int
	Same  float64
	// Margin is two standard errors of Same, counted by requests.
	Margin float64
}

// Fields that are compared on their own, too (internal/specialists, and what
// pictures and videos change).
const (
	FieldAll           = "all a client sees first"
	FieldMood          = "mood"
	FieldNotOpposite   = "mood: not the opposite"
	FieldToward        = "mood toward the names both found"
	FieldIntent        = "intent"
	FieldSignals       = "signals and advertising: all the same"
	FieldTopicInCommon = "topics: one in common"
	FieldTopicsSame    = "topics: all the same"
	FieldAreaInCommon  = "topics: an area in common"
	FieldNamesSame     = "names on our list: all the same"
)

// modelFields are what a reading on trial is compared by. applies false: the
// question has no answer for this text, so it doesn't count.
var modelFields = []struct {
	name string
	same func(a, b *core.Result) (same, applies bool)
}{
	{FieldAll, func(a, b *core.Result) (bool, bool) { return !WorthReading(a, b), true }},
	{FieldMood, equal(func(r *core.Result) string { return r.Sentiment })},
	{"mood, where neither says mixed", func(a, b *core.Result) (bool, bool) {
		return a.Sentiment == b.Sentiment, a.Sentiment != core.SentimentMixed && b.Sentiment != core.SentimentMixed
	}},
	{FieldNotOpposite, func(a, b *core.Result) (bool, bool) { return !opposite(a.Sentiment, b.Sentiment), true }},
	{FieldTopicInCommon, func(a, b *core.Result) (bool, bool) { return !apart(topics(a), topics(b)), true }},
	{FieldTopicsSame, equal(topics)},
	{FieldAreaInCommon, func(a, b *core.Result) (bool, bool) { return !apart(areas(a), areas(b)), true }},
	{"names: all the same", equal(func(r *core.Result) string { return joined(nameKeys(r)) })},
	{FieldNamesSame, equal(func(r *core.Result) string { return joined(knownNames(r)) })},
	{FieldToward, sameToward},
	{FieldIntent, equal(func(r *core.Result) string { return r.Intent })},
	{"emotion", equal(func(r *core.Result) string { return r.Emotion })},
	{"toxicity", equal(func(r *core.Result) string { return r.Toxicity })},
	{"spam", equal(func(r *core.Result) string { return yes(r.Spam) })},
	{"sarcasm", equal(func(r *core.Result) string { return yes(r.Sarcasm) })},
	{FieldSignals, equal(signalsOf)},
	{"language", equal(func(r *core.Result) string { return r.Lang })},
	{"dialect, both in Arabic", func(a, b *core.Result) (bool, bool) {
		return a.Dialect == b.Dialect, a.Lang == "ar" && b.Lang == "ar"
	}},
}

func equal(of func(*core.Result) string) func(a, b *core.Result) (bool, bool) {
	return func(a, b *core.Result) (bool, bool) { return of(a) == of(b), true }
}

// signalsOf are the signals, the kind of advertising and the possible breaches
// that a reading reports.
func signalsOf(r *core.Result) string {
	on := append([]string{r.AdType}, slices.Sorted(slices.Values(r.Legal))...)
	for _, s := range rareSignals {
		if s.of(r) {
			on = append(on, s.name)
		}
	}
	return joined(on)
}

func opposite(a, b string) bool {
	return a == "positive" && b == "negative" || a == "negative" && b == "positive"
}

// NameKey is a name's ID on our list, or its spelling.
func NameKey(e core.Entity) string {
	if e.ID != "" {
		return e.ID
	}
	return textnorm.Normalize(e.Name)
}

func nameKeys(r *core.Result) (ks []string) {
	for _, e := range r.Entities {
		ks = append(ks, NameKey(e))
	}
	return ks
}

func knownNames(r *core.Result) (ks []string) {
	for _, e := range r.Entities {
		if e.ID != "" {
			ks = append(ks, e.ID)
		}
	}
	return ks
}

// sameToward: the same mood toward every name that both readings have.
func sameToward(a, b *core.Result) (same, applies bool) {
	mood := map[string]string{}
	for _, e := range a.Entities {
		mood[NameKey(e)] = e.Sentiment
	}
	same = true
	for _, e := range b.Entities {
		if m, ok := mood[NameKey(e)]; ok {
			applies = true
			same = same && m == e.Sentiment
		}
	}
	return same, applies
}

// Agreements compares the pairs by every field.
func Agreements(pairs []TrialPair) []Agreement {
	out := make([]Agreement, len(modelFields))
	for i, f := range modelFields {
		a := Agreement{Field: f.name}
		by := map[int][]float64{}
		for _, p := range pairs {
			same, applies := f.same(p.Today, p.Other)
			if !applies {
				continue
			}
			v := 0.0
			if same {
				v = 1
			}
			a.Texts++
			a.Same += v
			by[p.Request] = append(by[p.Request], v)
		}
		if a.Texts > 0 {
			a.Same /= float64(a.Texts)
			a.Margin = 2 * clusterError(by, a.Same, a.Texts)
		}
		out[i] = a
	}
	return out
}

// Finding counts one thing that is seldom there: two models that never
// report it agree on almost every text.
type Finding struct {
	Name string
	// Today found it so often; Both: the other one too; Only: only that one.
	Today, Both, Only int
}

type signal struct {
	name string
	of   func(*core.Result) bool
}

// Moods counts each mood in the pairs, as Findings does the rare signals.
func Moods(pairs []TrialPair) []Finding {
	var signals []signal
	for _, m := range []string{core.SentimentPositive, core.SentimentNegative, core.SentimentNeutral, core.SentimentMixed} {
		signals = append(signals, signal{m, func(r *core.Result) bool { return r.Sentiment == m }})
	}
	return findings(pairs, signals)
}

// Given counts the topics and names that the readings give, each once a text:
// whether a model gives fewer, or others.
func Given(pairs []TrialPair) []Finding {
	lists := []struct {
		name string
		of   func(*core.Result) []string
	}{
		{"topics", func(r *core.Result) []string { return r.Topics }},
		{"topics' areas", func(r *core.Result) []string { return strings.Split(areas(r), sep) }},
		{"names", nameKeys},
		{"names on our list", knownNames},
	}
	out := make([]Finding, len(lists))
	for i, l := range lists {
		out[i].Name = l.name
		for _, p := range pairs {
			in := map[string]bool{}
			for _, k := range l.of(p.Today) {
				in[k] = true
			}
			delete(in, "")
			out[i].Today += len(in)
			seen := map[string]bool{"": true}
			for _, k := range l.of(p.Other) {
				switch {
				case seen[k]:
				case in[k]:
					out[i].Both++
				default:
					out[i].Only++
				}
				seen[k] = true
			}
		}
	}
	return out
}

var rareSignals = []signal{
	{"spam", func(r *core.Result) bool { return r.Spam }},
	{"sarcasm", func(r *core.Result) bool { return r.Sarcasm }},
	{"toxic", func(r *core.Result) bool { return r.Toxicity == "mild" || r.Toxicity == "severe" }},
	{"hate", func(r *core.Result) bool { return r.Hate }},
	{"threat", func(r *core.Result) bool { return r.Threat }},
	{"harassment", func(r *core.Result) bool { return r.Harassment }},
	{"urgent", func(r *core.Result) bool { return r.Urgent }},
	{"advertising", func(r *core.Result) bool { return r.AdType != "" }},
}

// Findings counts the rare signals in the pairs.
func Findings(pairs []TrialPair) []Finding { return findings(pairs, rareSignals) }

func findings(pairs []TrialPair, signals []signal) []Finding {
	out := make([]Finding, len(signals))
	for i, s := range signals {
		out[i].Name = s.name
		for _, p := range pairs {
			switch a, b := s.of(p.Today), s.of(p.Other); {
			case a && b:
				out[i].Today++
				out[i].Both++
			case a:
				out[i].Today++
			case b:
				out[i].Only++
			}
		}
	}
	return out
}

// SaysNothing counts the first and the second readings of the pairs that name no
// topic, or only "other".
func SaysNothing(pairs []TrialPair) (first, second int) {
	nothing := func(r *core.Result) int {
		if topics(r) == "" || topics(r) == "other" {
			return 1
		}
		return 0
	}
	for _, p := range pairs {
		first, second = first+nothing(p.Today), second+nothing(p.Other)
	}
	return first, second
}

// WorthReading reports whether two readings differ in what a client sees:
// the mood, a name of our list, or topics that have nothing in common.
func WorthReading(a, b *core.Result) bool {
	return a.Sentiment != b.Sentiment || apart(topics(a), topics(b)) ||
		!slices.Equal(slices.Sorted(slices.Values(knownNames(a))), slices.Sorted(slices.Values(knownNames(b))))
}
