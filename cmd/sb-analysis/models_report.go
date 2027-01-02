package main

import (
	"context"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/eval"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// trialPass is one reading of a trial's texts by one model.
type trialPass struct {
	way  string
	pass int
}

// byWay are a run's readings by who read them. What a way says about posts as a
// whole goes over today's first reading of them, whose names stay.
func byWay(rs []store.TrialReading) map[trialPass]map[string]core.Result {
	out := map[trialPass]map[string]core.Result{}
	for _, r := range rs {
		if r.Way == pipeline.TrialPictures {
			continue // of their pictures, not of the posts
		}
		k := trialPass{r.Way, r.Pass}
		if out[k] == nil {
			out[k] = map[string]core.Result{}
		}
		out[k][r.ContentID] = r.Result
	}
	first := out[trialPass{pipeline.TrialToday, 1}]
	for k, its := range out {
		if !pipeline.WholeWay(k.way) {
			continue
		}
		for id, r := range its {
			if text, ok := first[id]; ok {
				its[id] = pipeline.WholePost(text, r)
			} else {
				delete(its, id)
			}
		}
	}
	return out
}

// modelTotals is what a model's requests came to.
type modelTotals struct {
	model, reason                   string
	requests, texts, read, dropped  int
	outcomes                        map[string]int
	input, cached, output, thinking int
	usd                             float64
	ms                              []int64 // of the answered requests
}

// writeModelReport prints how a trial's models did beside today's. Counts
// only: never a text, a name or a topic, nor what a picture shows.
func writeModelReport(ctx context.Context, w io.Writer, st *store.Store, run string) error {
	texts, err := st.TrialTexts(ctx, run)
	if err != nil {
		return err
	}
	pictures, err := st.TrialPictures(ctx, run)
	if err != nil {
		return err
	}
	requests, err := st.TrialRequests(ctx, run)
	if err != nil {
		return err
	}
	readings, err := st.TrialReadings(ctx, run)
	if err != nil {
		return err
	}
	spent, err := st.TrialSpend(ctx)
	if err != nil {
		return err
	}
	if len(texts)+len(pictures) == 0 {
		return fmt.Errorf("run %q has no texts and no pictures", run)
	}
	by := byWay(readings)
	var order []trialPass
	totals := map[trialPass]*modelTotals{}
	for _, r := range requests {
		k := trialPass{r.Way, r.Pass}
		t := totals[k]
		if t == nil {
			t = &modelTotals{model: r.Model, outcomes: map[string]int{}}
			totals[k] = t
			order = append(order, k)
		}
		t.requests++
		t.outcomes[r.Outcome]++
		t.texts += r.Texts
		t.read += r.Answered
		t.dropped += r.InvalidTopics
		t.input += r.Input
		t.cached += r.Cached
		t.output += r.Output
		t.thinking += r.Thinking
		t.usd += r.CostUSD
		if r.Outcome == store.TrialError || r.Outcome == store.TrialRejected {
			t.reason = r.Error
		} else {
			t.ms = append(t.ms, r.LatencyMS)
		}
	}
	o := &ew{w: w}
	kinds := map[string]int{}
	asked := map[int]bool{}
	for _, x := range texts {
		kinds[x.Route]++
		kinds[platformName(x.ContentID)]++
		asked[x.Request] = true
	}
	what := "texts"
	if len(pictures) > 0 {
		what = "pictures"
		for _, x := range pictures {
			kinds[x.Job.Platform]++
		}
		o.printf("run %s: %d pictures (%s)\n", run, len(pictures), counted(kinds))
	} else {
		o.printf("run %s: %d texts in %d requests (%s)\n", run, len(texts), len(asked), counted(kinds))
	}
	if slices.ContainsFunc(order, func(k trialPass) bool { return pipeline.WholeWay(k.way) }) {
		o.printf("today+about and today+seen were asked about posts as a whole only: their names, language and toxicity are those of today's first reading.\n")
	}
	o.printf("this run and all others so far: $%.2f\n\n", spent)
	t := table(o)
	t.printf("\tmodel\trequests\tok\tnot the JSON asked for\tcut short\trefused\trejected\tno answer\t%s asked\tread\ttopics not on the list\t\n", what)
	for i, k := range order {
		x := totals[k]
		t.printf("%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t\n", mark(i), passName(k, x), x.requests, x.outcomes[store.TrialOK], x.outcomes[store.TrialInvalid],
			x.outcomes[store.TrialCutShort], x.outcomes[store.TrialRefused], x.outcomes[store.TrialRejected], x.outcomes[store.TrialError], x.texts, x.read, x.dropped)
	}
	t.end()
	t = table(o)
	t.printf("\n\ttokens in\tcached\tout\tof it thinking\tseconds, median\tslowest tenth\tcost\tper 1,000 %s read\t\n", what)
	for i, k := range order {
		x := totals[k]
		per := "-"
		if x.read > 0 {
			per = fmt.Sprintf("$%.3f", 1000*x.usd/float64(x.read))
		}
		t.printf("%s\t%d\t%d\t%d\t%d\t%s\t%s\t$%.3f\t%s\t\n", mark(i), x.input, x.cached, x.output, x.thinking, seconds(x.ms, 0.5), seconds(x.ms, 0.9), x.usd, per)
	}
	t.end()
	for i, k := range order {
		if r := totals[k].reason; r != "" {
			o.printf("%s failed at last with: %s\n", mark(i), r)
		}
	}
	if len(pictures) > 0 {
		seen, err := st.TrialPictureReadings(ctx, run)
		if err != nil {
			return err
		}
		return writePictureReport(o, order, seen)
	}
	// Everything below is beside the first reading by today's model.
	var cols []int
	pairs := map[int][]pipeline.TrialPair{}
	groups := map[string]map[int][]pipeline.TrialPair{}
	first := by[trialPass{pipeline.TrialToday, 1}]
	for i, k := range order {
		if k == (trialPass{pipeline.TrialToday, 1}) || len(by[k]) == 0 {
			continue
		}
		for _, x := range texts {
			a, ok := first[x.ContentID]
			b, too := by[k][x.ContentID]
			if !ok || !too {
				continue
			}
			p := pipeline.TrialPair{Request: x.Request, Today: &a, Other: &b}
			pairs[i] = append(pairs[i], p)
			for _, g := range []string{routeName(x.Route), platformName(x.ContentID)} {
				if groups[g] == nil {
					groups[g] = map[int][]pipeline.TrialPair{}
				}
				groups[g][i] = append(groups[g][i], p)
			}
		}
		if len(pairs[i]) > 0 {
			cols = append(cols, i)
		}
	}
	if len(cols) == 0 {
		o.printf("\nno text read by today's model and another one yet\n")
		return o.err
	}
	o.printf("\nthe same as today's model said the first time, in %% of the texts ± margin.\n%s is today's model again: more than it nobody can reach.\n", mark(cols[0]))
	t = table(o)
	t.row(cols, "", mark)
	t.row(cols, "texts", func(i int) string { return fmt.Sprint(len(pairs[i])) })
	all := map[int][]pipeline.Agreement{}
	for _, i := range cols {
		all[i] = pipeline.Agreements(pairs[i])
	}
	for f, a := range all[cols[0]] {
		t.row(cols, a.Field, func(i int) string { return share(all[i][f]) })
	}
	t.end()
	o.printf("\nthe mood alone, by kind and platform\n")
	t = table(o)
	t.row(cols, "", mark)
	names := make([]string, 0, len(groups))
	for g := range groups {
		names = append(names, g)
	}
	slices.Sort(names)
	for _, g := range names {
		t.row(cols, g, func(i int) string {
			for _, a := range pipeline.Agreements(groups[g][i]) {
				if a.Field == "mood" {
					return share(a)
				}
			}
			return "-"
		})
	}
	t.end()
	counts := func(title string, count func([]pipeline.TrialPair) []pipeline.Finding) {
		o.printf("\n%s: how often today's model found it, and of these the other one too, then how often only the other one did\n", title)
		t := table(o)
		t.row(cols, "", mark)
		found := map[int][]pipeline.Finding{}
		for _, i := range cols {
			found[i] = count(pairs[i])
		}
		for f, x := range found[cols[0]] {
			t.row(cols, x.Name, func(i int) string {
				y := found[i][f]
				return fmt.Sprintf("%d: %d, +%d", y.Today, y.Both, y.Only)
			})
		}
		t.end()
	}
	counts("topics and names, all texts together", pipeline.Given)
	counts("each mood", pipeline.Moods)
	counts("what is seldom there", pipeline.Findings)
	if err := writeMediaReport(ctx, o, st, texts, readings, by, order); err != nil {
		return err
	}
	for k := range by {
		if pipeline.WholeWay(k.way) {
			return writeWhere(ctx, o, st, []string{run})
		}
	}
	return o.err
}

// writePictureReport prints what the models saw in the same pictures, beside
// the first reading by today's model.
func writePictureReport(o *ew, order []trialPass, readings []store.TrialPictureReading) error {
	by := map[trialPass]map[string]*core.MediaResult{}
	for i, r := range readings {
		k := trialPass{r.Way, r.Pass}
		if by[k] == nil {
			by[k] = map[string]*core.MediaResult{}
		}
		by[k][r.MediaID] = &readings[i].Result
	}
	first := by[trialPass{pipeline.TrialToday, 1}]
	var cols []int
	all := map[int]eval.ImageAgreement{}
	for i, k := range order {
		if k == (trialPass{pipeline.TrialToday, 1}) || strings.HasPrefix(k.way, pipeline.TrialWriting) {
			continue
		}
		var pairs []eval.ImagePair
		for id, other := range by[k] {
			if today := first[id]; today != nil {
				pairs = append(pairs, eval.ImagePair{Outcome: store.TrialOK, Reference: today, Other: other})
			}
		}
		if len(pairs) > 0 {
			all[i] = eval.CompareImages(pairs)
			cols = append(cols, i)
		}
	}
	if len(cols) == 0 {
		o.printf("\nno picture read by today's model and another one yet\n")
		if hasWriting(order) {
			return writeWriting(o, order, by)
		}
		return o.err
	}
	o.printf("\nthe same as today's model said the first time, in %% of the pictures ± margin.\n%s is today's model again: more than it nobody can reach.\n", mark(cols[0]))
	t := table(o)
	t.row(cols, "", mark)
	t.row(cols, "pictures", func(i int) string { return fmt.Sprint(all[i].Answered) })
	of := func(share float64, n int) string {
		return fmt.Sprintf("%.1f ± %.1f", 100*share, 196*math.Sqrt(share*(1-share)/float64(n)))
	}
	judges := func(i int) bool { return order[i].way != pipeline.TrialSee } // the other only says what is there
	t.row(cols, "mood", func(i int) string {
		if !judges(i) {
			return "not asked"
		}
		return of(all[i].Sentiment, all[i].Answered)
	})
	t.row(cols, "people in it, or none", func(i int) string { return of(all[i].People, all[i].Answered) })
	t.row(cols, "writing: either read some, both did", func(i int) string { return fmt.Sprintf("%d, %d", all[i].Text, all[i].TextBoth) })
	t.end()
	o.printf("\nwhat today's model found in them, and how much of it the other one too, then how much only the other one did\n")
	t = table(o)
	t.row(cols, "", mark)
	found := func(name string, judged bool, of func(eval.ImageAgreement) eval.PRF) {
		t.row(cols, name, func(i int) string {
			x := of(all[i])
			if judged && !judges(i) {
				return "not asked"
			}
			if x.TP+x.FN == 0 {
				return fmt.Sprintf("0: -, +%d", x.FP)
			}
			return fmt.Sprintf("%d: %.1f%%, +%d", x.TP+x.FN, 100*x.R, x.FP)
		})
	}
	found("words of the writing", false, func(a eval.ImageAgreement) eval.PRF { return a.Words })
	found("logos", false, func(a eval.ImageAgreement) eval.PRF { return a.Logos })
	found("names", false, func(a eval.ImageAgreement) eval.PRF { return a.Entities })
	found("topics", true, func(a eval.ImageAgreement) eval.PRF { return a.Topics })
	rare := map[string]bool{}
	for _, i := range cols {
		for f := range all[i].Rare {
			rare[f] = true
		}
	}
	for _, f := range slices.Sorted(maps.Keys(rare)) {
		kind, what, _ := strings.Cut(f, ": ")
		found(f, kind == "ad" || kind == "legal" && !slices.Contains(prompt.VisualFlags, what), func(a eval.ImageAgreement) eval.PRF { return a.Rare[f] })
	}
	t.end()
	writeWidths(o, order, by)
	if hasWriting(order) {
		return writeWriting(o, order, by)
	}
	return o.err
}

func mark(i int) string { return fmt.Sprintf("[%d]", i+1) }

func passName(k trialPass, x *modelTotals) string {
	switch {
	case k.way != pipeline.TrialToday && k.pass == 2:
		return k.way + " again"
	case k.way != pipeline.TrialToday:
		return k.way
	case k.pass == 1:
		return "today's, " + x.model
	}
	return "today's again"
}

func share(a pipeline.Agreement) string {
	switch {
	case a.Texts == 0:
		return "-"
	case math.IsInf(a.Margin, 0):
		return fmt.Sprintf("%.0f", 100*a.Same)
	}
	return fmt.Sprintf("%.1f ± %.1f", 100*a.Same, 100*a.Margin)
}

// seconds is the time that a share q of the requests stayed under.
func seconds(ms []int64, q float64) string {
	if len(ms) == 0 {
		return "-"
	}
	s := slices.Sorted(slices.Values(ms))
	return fmt.Sprintf("%.1f", float64(s[int(q*float64(len(s)-1))])/1000)
}

func routeName(route string) string {
	if route == core.RoutePost {
		return "posts"
	}
	return "comments"
}

func platformName(contentID string) string {
	code := core.PlatformCode(contentID)
	for _, p := range trialPlatforms {
		if p.code == code {
			return p.name
		}
	}
	return code
}

func counted(n map[string]int) string {
	var out []string
	for name, c := range n {
		out = append(out, fmt.Sprintf("%s %d", name, c))
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

// reportTable is a table on its way into o.
type reportTable struct {
	ew
	o  *ew
	tw *tabwriter.Writer
}

func table(o *ew) *reportTable {
	tw := tabwriter.NewWriter(o.w, 2, 4, 2, ' ', 0)
	return &reportTable{ew: ew{w: tw}, o: o, tw: tw}
}

// row prints a line with a cell for each model.
func (t *reportTable) row(cols []int, name string, cell func(i int) string) {
	t.printf("%s\t", name)
	for _, i := range cols {
		t.printf("%s\t", cell(i))
	}
	t.printf("\n")
}

func (t *reportTable) end() {
	if t.err == nil {
		t.err = t.tw.Flush()
	}
	if t.o.err == nil {
		t.o.err = t.err
	}
}
