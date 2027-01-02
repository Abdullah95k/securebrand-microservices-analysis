package main

import (
	"fmt"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/eval"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// writeWidths prints what a smaller picture costs: on the same pictures, what
// today's model finds again when it is asked once more, and what it finds in
// the smaller one. Counts only.
func writeWidths(o *ew, order []trialPass, by map[trialPass]map[string]*core.MediaResult) {
	first, again := by[trialPass{pipeline.TrialToday, 1}], by[trialPass{pipeline.TrialToday, 2}]
	for _, k := range order {
		way, err := pipeline.ParseModelWay(k.way)
		if err != nil || way.Model != pipeline.TrialToday || way.Width == 0 {
			continue
		}
		var noise, small widthPairs
		for id, got := range by[k] {
			if a, b := first[id], again[id]; a != nil && b != nil {
				noise.add(a, b)
				small.add(a, got)
			}
		}
		if len(small.pairs) == 0 {
			continue
		}
		o.printf("\nthe %d pictures with writing in them that %s read, at most %d pixels wide: how much of what today's model found the first time it finds when asked again, and in the smaller picture, then how much more it found\n", len(small.pairs), k.way, way.Width)
		t := table(o)
		t.printf("\tasked again\tsmaller\t\n")
		a, b := eval.CompareImages(noise.pairs), eval.CompareImages(small.pairs)
		line := func(name, a, b string) { t.printf("%s\t%s\t%s\t\n", name, a, b) }
		for _, kind := range append([]string{""}, wordKinds...) {
			name := "writing: " + kind
			if kind == "" {
				name = "writing: all words"
			}
			line(name, noise.writing(kind).String(), small.writing(kind).String())
		}
		line("writing: none at all now", fmt.Sprint(noise.silent), fmt.Sprint(small.silent))
		line("description: its words", noise.described.String(), small.described.String())
		prf := func(x eval.PRF) string { return found{x.TP + x.FN, x.TP, x.FP}.String() }
		line("names", prf(a.Entities), prf(b.Entities))
		line("topics", prf(a.Topics), prf(b.Topics))
		line("logos", prf(a.Logos), prf(b.Logos))
		line("the same mood", fmt.Sprintf("%.1f%%", 100*a.Sentiment), fmt.Sprintf("%.1f%%", 100*b.Sentiment))
		line("people in it, or none", fmt.Sprintf("%.1f%%", 100*a.People), fmt.Sprintf("%.1f%%", 100*b.People))
		t.end()
	}
}

// widthPairs are two readings each of the same pictures.
type widthPairs struct {
	pairs     []eval.ImagePair
	described found
	silent    int // the first found writing, the second none
}

func (p *widthPairs) add(a, b *core.MediaResult) {
	p.pairs = append(p.pairs, eval.ImagePair{Outcome: store.TrialOK, Reference: a, Other: b})
	p.described.add(wordsOf(a.Description), wordsOf(b.Description), "")
	if len(wordsOf(a.TextInImage)) > 0 && len(wordsOf(b.TextInImage)) == 0 {
		p.silent++
	}
}

func (p *widthPairs) writing(kind string) found {
	var f found
	for _, x := range p.pairs {
		f.add(wordsOf(x.Reference.TextInImage), wordsOf(x.Other.TextInImage), kind)
	}
	return f
}
