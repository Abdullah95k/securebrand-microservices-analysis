package pipeline

import (
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// Reread is a text that was read twice the usual way and once another way.
type Reread struct {
	// Request tells which texts were read together.
	Request             int
	First, Again, Other *core.Result
}

// Moves says how often a field of a trial's report (FieldAll and the others)
// differs between the two usual readings, and how often between the other one
// and those two, as TrialDiffs does for other fields. Two usual readings are as
// good as each other: measured by both, the other way's figure swings less.
func Moves(texts []Reread, field string) FieldDiff {
	d := FieldDiff{Field: field}
	var same func(a, b *core.Result) (bool, bool)
	for _, f := range modelFields {
		if f.name == field {
			same = f.same
		}
	}
	if same == nil {
		return d
	}
	differs := func(a, b *core.Result) float64 {
		if is, applies := same(a, b); is || !applies {
			return 0
		}
		return 1
	}
	more := map[int][]float64{}
	for _, t := range texts {
		n, o := differs(t.First, t.Again), (differs(t.First, t.Other)+differs(t.Again, t.Other))/2
		d.Texts++
		d.Noise, d.Way = d.Noise+n, d.Way+o
		more[t.Request] = append(more[t.Request], o-n)
	}
	if d.Texts > 0 {
		d.Noise, d.Way = d.Noise/float64(d.Texts), d.Way/float64(d.Texts)
		d.Margin = 2 * clusterError(more, d.Way-d.Noise, d.Texts)
	}
	return d
}
