package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
)

// topicsCompare reads a sample of recent texts with every way of listing the
// topic IDs in the request (analysis.topics.schema_ids), today's twice, and
// prints how far the readings differ. It makes paid calls, inside the day's
// budget; it stores no reading and publishes nothing. Counts only.
//
// With --pages it asks something else of long posts: how far their readings
// change when the request names one page for all of them, as the posts' route
// did until 29 December 2026.
//
// With --cheaper it asks the three ways of asking that cost less (prompt.Form),
// each alone and all together, and says of each whether it passes.
type topicsCompare struct {
	comments, posts int
	perPost, days   int
	seed            uint64
	maxUSD          float64
	pages, cheaper  bool
	pack            int
}

func topicsCompareCmd(args []string) error {
	var c topicsCompare
	fs := flag.NewFlagSet("topics compare", flag.ExitOnError)
	fs.IntVar(&c.comments, "comments", 400, "comments to read")
	fs.IntVar(&c.posts, "posts", 100, "long posts to read")
	fs.IntVar(&c.perPost, "per-post", 20, "at most this many comments of one post")
	fs.IntVar(&c.days, "days", 3, "texts published in the last days")
	fs.Uint64Var(&c.seed, "seed", 1, "another seed draws other texts")
	fs.Float64Var(&c.maxUSD, "max-usd", 1, "refuse to start, or stop, above this cost")
	fs.BoolVar(&c.pages, "pages", false, "compare long posts under their own page with the same under their request's first page (--comments is ignored)")
	fs.BoolVar(&c.cheaper, "cheaper", false, "compare today's requests with several posts' comments in one, the short topic list, answers without empty fields, and all three")
	fs.IntVar(&c.pack, "pack", 20, "with --cheaper: comments in one request at most")
	return withApp("topics", args, fs, func(ctx context.Context, a *app.App) error {
		if err := a.RefreshTaxonomy(ctx); err != nil {
			return err
		}
		if err := a.RefreshEntities(ctx); err != nil {
			return err
		}
		return c.run(ctx, a.Pipeline, os.Stdout)
	})
}

// compareWays: the first two are today's way, for the noise.
var compareWays = []pipeline.Way{{Form: prompt.Form{IDs: prompt.TopicIDsAll}}, {Form: prompt.Form{IDs: prompt.TopicIDsAll}},
	{Form: prompt.Form{IDs: prompt.TopicIDsTopics}}, {Form: prompt.Form{IDs: prompt.TopicIDsNone}}}

// pageWays: the first two name each post's own page, for the noise.
func pageWays(p *pipeline.Pipeline) []pipeline.Way {
	f := p.Form()
	return []pipeline.Way{{Form: f}, {Form: f}, {Form: f, FirstPage: true}}
}

// cheaperWays: the first two are the way before any of the three, for the noise.
// Posts never share a request, so for them packing isn't asked alone.
func cheaperWays(p *pipeline.Pipeline, route string, pack int) []pipeline.Way {
	f := prompt.Form{IDs: prompt.TopicIDs(p.Cfg.Topics.SchemaIDs)}
	threads, names, skip, all := f, f, f, f
	threads.Threads, names.ShortNames, skip.SkipEmpty = true, true, true
	all.Threads, all.ShortNames, all.SkipEmpty = true, true, true
	ways := []pipeline.Way{{Name: "today", Form: f}, {Name: "today", Form: f}}
	if route == core.RouteComment {
		ways = append(ways, pipeline.Way{Name: "packed", Form: threads, Pack: pack})
	}
	return append(ways, pipeline.Way{Name: "short topic list", Form: names}, pipeline.Way{Name: "no empty fields", Form: skip},
		pipeline.Way{Name: "all three", Form: all, Pack: pack})
}

func (c topicsCompare) run(ctx context.Context, p *pipeline.Pipeline, w io.Writer) error {
	if c.perPost < 1 || c.days < 1 || c.maxUSD <= 0 {
		return errors.New("--per-post, --days and --max-usd must be above 0")
	}
	trial := &pipeline.TopicIDsTrial{P: p, Ways: compareWays, MaxUSD: c.maxUSD}
	switch {
	case c.pages && c.cheaper:
		return errors.New("--pages and --cheaper are two questions: one at a time")
	case c.cheaper && (c.pack < 2 || c.pack > p.Cfg.Grouping.MaxItems):
		return fmt.Errorf("--pack must be from 2 to %d", p.Cfg.Grouping.MaxItems)
	case c.pages:
		c.comments, trial.Ways = 0, pageWays(p)
	}
	waysOf := func(route string) []pipeline.Way {
		if c.cheaper {
			return cheaperWays(p, route, c.pack)
		}
		return trial.Ways
	}
	routes := []struct {
		name, label string
		n           int
		items       []core.Item
	}{{name: core.RouteComment, label: "comments (and short posts)", n: c.comments}, {name: core.RoutePost, label: "long posts", n: c.posts}}
	var usd float64
	for i := range routes {
		r := &routes[i]
		if r.n <= 0 {
			continue
		}
		var err error
		if r.items, err = p.Store.SampleTexts(ctx, r.name, time.Now().AddDate(0, 0, -c.days), r.n, c.perPost, c.seed); err != nil {
			return err
		}
		trial.Ways = waysOf(r.name)
		est, err := trial.Estimate(ctx, r.name, r.items)
		if err != nil {
			return err
		}
		usd += est
	}
	if usd > c.maxUSD {
		return fmt.Errorf("about $%.2f, above --max-usd %.2f: fewer texts, or a higher limit", usd, c.maxUSD)
	}
	if ok, err := p.Budget.Allow(ctx, pipeline.RouteCompare, usd, false); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("about $%.2f: today's budget doesn't have it any more", usd)
	}
	o := &ew{w: w}
	tax := p.Taxonomy()
	o.printf("topic list %s: %d topics. Expected cost: $%.2f, at real-time prices\n", tax.Version, tax.Len(), usd)
	if c.cheaper {
		o.printf("the short list: %d of %d characters; %d topics keep their Arabic name\n",
			utf8.RuneCountInString(tax.ShortPrompt()), utf8.RuneCountInString(tax.Prompt()), tax.KeepArabic())
	}
	for _, r := range routes {
		if len(r.items) == 0 {
			continue
		}
		trial.Ways = waysOf(r.name)
		texts, ways, err := trial.Run(ctx, r.name, r.items)
		if err != nil {
			return err
		}
		o.printf("\n%s: %d texts, each read %d times\n", r.label, len(texts), len(ways))
		if c.pages {
			texts = slices.DeleteFunc(texts, func(x pipeline.TrialText) bool { return !x.OtherPage })
			o.printf("%d of them are of another page than their request's first. Below, these alone\n", len(texts))
			printPageBrands(o, texts, ways)
		}
		if err := printWays(o, texts, ways); err != nil {
			return err
		}
		if c.cheaper {
			if err := printCheaper(o, texts, ways); err != nil {
				return err
			}
		}
	}
	return o.err
}

// printCheaper prints what a request of each way took, what each reading found,
// and whether the way passes: none of the fields that decide differs more than
// two readings of today do, and hardly a text stays without an answer.
func printCheaper(o *ew, texts []pipeline.TrialText, ways []pipeline.TrialWay) error {
	o.printf("\ntokens, and the cost of 1,000 texts in batches at these prices\n")
	tw := tabwriter.NewWriter(o.w, 2, 4, 2, ' ', 0)
	t := &ew{w: tw}
	t.printf("way\ttexts a request\tfixed\tthe texts' part\tanswer, a text\t1,000 texts\n")
	for i, w := range ways {
		n, read := max(w.Requests-w.Failed, 1), max(len(texts)-pipeline.Unread(texts, i), 1)
		t.printf("%s\t%.1f\t%d\t%d\t%.0f\t$%.3f\n", w.Way, float64(read)/float64(n), (w.Usage.CacheReadTokens+w.Usage.CacheWriteTokens)/n,
			w.Usage.InputTokens/n, float64(w.Usage.OutputTokens)/float64(read), 1000*w.USD/2/float64(read))
	}
	t.printf("\nfound\t")
	found := make([][]pipeline.Finding, len(ways))
	for i, w := range ways {
		found[i] = pipeline.Found(texts, i)
		t.printf("%s\t", w.Way)
	}
	t.printf("\n")
	for f := range found[0] {
		t.printf("%s\t", found[0][f].Name)
		for i := range ways {
			t.printf("%d\t", found[i][f].Today)
		}
		t.printf("\n")
	}
	if t.err != nil {
		return t.err
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	o.printf("\n")
	usual := max(pipeline.Unread(texts, 0), pipeline.Unread(texts, 1))
	for i := 2; i < len(ways); i++ {
		var why []string
		for _, d := range pipeline.TrialDiffs(texts, i) {
			switch {
			case !d.Decides():
			case d.Texts == 0 || math.IsInf(d.Margin, 0):
				why = append(why, d.Field+" (too few requests to tell)")
			case d.Above():
				why = append(why, d.Field)
			}
		}
		if n := pipeline.Unread(texts, i); float64(n-usual) > 0.01*float64(len(texts)) {
			why = append(why, fmt.Sprintf("%d texts without an answer", n))
		}
		if len(why) == 0 {
			o.printf("%s: PASSES\n", ways[i].Way)
			continue
		}
		o.printf("%s: DOESN'T PASS: %s\n", ways[i].Way, strings.Join(why, "; "))
	}
	return o.err
}

// printPageBrands prints how many texts were read as naming a brand that stands in
// the name of their request's first page, which isn't theirs.
func printPageBrands(o *ew, texts []pipeline.TrialText, ways []pipeline.TrialWay) {
	for i, w := range ways {
		var could, named int
		for _, x := range texts {
			r := x.Results[i]
			if r == nil || len(x.Brands) == 0 {
				continue
			}
			could++
			if slices.ContainsFunc(r.Entities, func(e core.Entity) bool { return slices.Contains(x.Brands, e.ID) }) {
				named++
			}
		}
		o.printf("reading %d (%s): %d of %d name a brand found in the first page's name\n", i+1, w.Way, named, could)
	}
}

// printWays prints what each way took and gave, then how far it differs.
func printWays(o *ew, texts []pipeline.TrialText, ways []pipeline.TrialWay) error {
	tw := tabwriter.NewWriter(o.w, 2, 4, 2, ' ', 0)
	t := &ew{w: tw}
	t.printf("way\trequests\tfailed\ttexts read\ttopics\tnot on the list\tproposals\tunknown parent\tfixed part, tokens\tcost\n")
	for i, w := range ways {
		var read, topics, proposals int
		for _, x := range texts {
			if r := x.Results[i]; r != nil {
				read++
				topics += len(r.Topics)
				proposals += len(r.NewTopics)
			}
		}
		fixed := 0
		if n := w.Requests - w.Failed; n > 0 {
			fixed = (w.Usage.CacheReadTokens + w.Usage.CacheWriteTokens) / n
		}
		t.printf("%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t$%.3f\n", w.Way, w.Requests, w.Failed, read, topics, w.Problems.InvalidTopics,
			proposals, w.Problems.InvalidParents, fixed, w.USD)
	}
	if t.err != nil {
		return t.err
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	for i := 2; i < len(ways); i++ {
		o.printf("\nhow often %q differs from %q, beside two readings with %q\n", ways[i].Way, ways[0].Way, ways[0].Way)
		tw := tabwriter.NewWriter(o.w, 2, 4, 2, ' ', 0)
		t := &ew{w: tw}
		t.printf("\ttexts\tthe two\tthis way\tmore\t\n")
		for _, d := range pipeline.TrialDiffs(texts, i) {
			verdict := "within the noise"
			switch {
			case math.IsInf(d.Margin, 0) || d.Texts == 0:
				verdict = "too few requests to tell"
			case d.Above():
				verdict = "ABOVE THE NOISE"
			}
			t.printf("%s\t%d\t%.1f%%\t%.1f%%\t%+.1f ± %.1f\t%s\n", d.Field, d.Texts, 100*d.Noise, 100*d.Way, 100*(d.Way-d.Noise), 100*d.Margin, verdict)
		}
		if t.err != nil {
			return t.err
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	return nil
}
