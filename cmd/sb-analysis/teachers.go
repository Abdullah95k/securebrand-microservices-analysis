package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/openaicompat"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/specialists"
)

// teach has open models name the topics of a trial's texts, and says how far
// each, and every two of them together, agree with today's model. Counts only.
func (c specialistsAsk) teach(ctx context.Context, p *pipeline.Pipeline, pc config.Provider, w io.Writer) error {
	var ways []pipeline.ModelWay
	for s := range strings.SplitSeq(c.teachers, ",") {
		way, err := pipeline.ParseModelWay(s)
		if err != nil {
			return err
		}
		switch {
		case way.Single || way.Texts > 0:
			return fmt.Errorf("%s: a teacher is a MODEL[@EFFORT], and reads every text", strings.TrimSpace(s))
		case !p.Pricing.Known(way.Model):
			return fmt.Errorf("no price for %q in analysis.pricing", way.Model)
		case slices.ContainsFunc(ways, func(o pipeline.ModelWay) bool { return o.Name() == way.Name() }):
			return fmt.Errorf("%s is there twice", way.Name())
		}
		ways = append(ways, way)
	}
	texts, err := (&specialists.Trial{P: p, Run: c.run}).Texts(ctx)
	if err != nil {
		return err
	}
	t := &specialists.Teachers{P: p, Run: c.run, MaxUSD: c.maxUSD, AllUSD: c.allUSD,
		Others: openaicompat.New(openaicompat.Config{BaseURL: pc.BaseURL, APIKey: pc.APIKey, Timeout: 5 * time.Minute, MaxRetries: 2, OldMaxTokens: true})}
	o := &numbered{ew: ew{w: w}}
	enough, asked := t.Ask(ctx, ways, texts, func(usd, spent float64) error {
		o.line("run %s: %d models name the topics of %d texts; expected cost at most about $%.2f, and it stops at $%.2f; all trials so far $%.2f of $%.2f",
			c.run, len(ways), len(texts), usd, c.maxUSD, spent, c.allUSD)
		return o.err
	})
	if o.n == 0 { // nothing was asked
		return asked
	}
	if !enough && asked == nil {
		o.line("the money for this run is used up: the dearest models read only some of the texts, or none")
	}
	// What was answered is shown, however it ended.
	r, err := t.Report(ctx, texts)
	if err != nil {
		return errors.Join(asked, err)
	}
	writeTeachers(o, r)
	return errors.Join(asked, o.err)
}

func writeTeachers(o *numbered, r *specialists.Lessons) {
	of := func(n, all int) string { return fmt.Sprintf("%.1f%%", 100*float64(n)/float64(max(all, 1))) }
	per := func(n, all int) string { return fmt.Sprintf("%.2f", float64(n)/float64(max(all, 1))) }
	agree := func(x specialists.Read) string {
		share := func(a pipeline.Agreement) string {
			if math.IsInf(a.Margin, 0) { // one request says nothing about chance
				return fmt.Sprintf("%.1f", 100*a.Same)
			}
			return fmt.Sprintf("%.1f ± %.1f", 100*a.Same, 100*a.Margin)
		}
		return fmt.Sprintf("one in common %s, all the same %s, an area in common %s", share(x.InCommon), share(x.Same), share(x.Area))
	}
	counts := func(m map[string]int) string {
		var out []string
		for _, k := range slices.Sorted(maps.Keys(m)) {
			out = append(out, fmt.Sprintf("%s %d", k, m[k]))
		}
		return strings.Join(out, ", ")
	}
	var usd float64
	for _, a := range r.Asked {
		usd += a.USD
		o.line("asked | %s | %d requests (%s) | %d texts, no answer for %d | topics not on the list: %d | tokens: %d in, %d more from the server's cache, %d out, %d of these thinking | %.1f s a request | $%.3f, $%.3f per 1,000 texts",
			a.Way, a.Requests, counts(a.Outcomes), a.Texts, a.Texts-a.Answered, a.Wrong, a.Input, a.Cached, a.Output, a.Thinking,
			a.Took.Seconds(), a.USD, 1000*a.USD/float64(max(a.Texts, 1)))
		if a.Reason != "" {
			o.line("asked | %s | why the last failed: %s", a.Way, a.Reason)
		}
	}
	for _, x := range r.Today {
		o.line("topics | %s | %s | %d texts | beside the first reading: %s", x.Kind, x.Way, x.Texts, agree(x))
	}
	labels := func(l specialists.Labels, topics int) string {
		return fmt.Sprintf("of these topics %s are in one of today's readings or both, %s in both | of the %d topics both of today's readings gave, %s",
			of(l.Right, topics), of(l.Sure, topics), l.Known, of(l.Found, l.Known))
	}
	for _, l := range r.Lessons {
		if l.Answered == 0 {
			o.line("topics | %s | %s | %d texts, none answered", l.Kind, l.Way, l.Texts)
			continue
		}
		o.line("topics | %s | %s | %d of %d texts answered | beside today's first reading: %s | beside the second: %s | %s topics a text, none for %d texts | %s",
			l.Kind, l.Way, l.Answered, l.Texts, agree(l.First), agree(l.Second), per(l.Topics, l.Answered), l.None, labels(l.Labels, l.Topics))
	}
	// The surest pairs first, each kind apart.
	pairs := slices.Clone(r.Pairs)
	sure := func(p specialists.Pair) float64 { return float64(p.Right) / float64(max(p.Topics, 1)) }
	slices.SortStableFunc(pairs, func(a, b specialists.Pair) int {
		if a.Kind != b.Kind {
			return -cmp.Compare(a.Kind, b.Kind) // posts first
		}
		return cmp.Compare(sure(b), sure(a))
	})
	for _, p := range pairs {
		o.line("both say | %s | %s + %s | %d texts, the same topics in %s | a topic both gave in %s of the texts, %s topics a text | %s | both gave none for %d texts, and one of today's readings or both none for %d of them",
			p.Kind, p.A, p.B, p.Texts, of(p.Same, p.Texts), of(p.Some, p.Texts), per(p.Topics, p.Texts), labels(p.Labels, p.Topics), p.None, p.NoneRight)
	}
	o.line("cost of these models on this run's texts: $%.3f", usd)
}
