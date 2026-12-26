package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"text/tabwriter"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
)

// topicsCompare reads a sample of recent texts with every way of listing the
// topic IDs in the request (analysis.topics.schema_ids), today's twice, and
// prints how far the readings differ. It makes paid calls, inside the day's
// budget; it stores no reading and publishes nothing. Counts only.
type topicsCompare struct {
	comments, posts int
	perPost, days   int
	seed            uint64
	maxUSD          float64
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
var compareWays = []prompt.TopicIDs{prompt.TopicIDsAll, prompt.TopicIDsAll, prompt.TopicIDsTopics, prompt.TopicIDsNone}

func (c topicsCompare) run(ctx context.Context, p *pipeline.Pipeline, w io.Writer) error {
	if c.perPost < 1 || c.days < 1 || c.maxUSD <= 0 {
		return errors.New("--per-post, --days and --max-usd must be above 0")
	}
	trial := &pipeline.TopicIDsTrial{P: p, Ways: compareWays, MaxUSD: c.maxUSD}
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
	o.printf("topic list %s: %d topics. Expected cost: $%.2f, at real-time prices\n", p.Taxonomy().Version, p.Taxonomy().Len(), usd)
	for _, r := range routes {
		if len(r.items) == 0 {
			continue
		}
		texts, ways, err := trial.Run(ctx, r.name, r.items)
		if err != nil {
			return err
		}
		o.printf("\n%s: %d texts, each read %d times\n", r.label, len(texts), len(ways))
		if err := printWays(o, texts, ways); err != nil {
			return err
		}
	}
	return o.err
}

// printWays prints what each way took and gave, then how far it differs.
func printWays(o *ew, texts []pipeline.TrialText, ways []pipeline.TrialWay) error {
	tw := tabwriter.NewWriter(o.w, 2, 4, 2, ' ', 0)
	t := &ew{w: tw}
	t.printf("schema_ids\trequests\tfailed\ttexts read\ttopics\tnot on the list\tproposals\tunknown parent\tfixed part, tokens\tcost\n")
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
