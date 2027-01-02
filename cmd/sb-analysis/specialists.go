package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/embed"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/specialists"
)

// specialistsAsk is "sb-analysis specialists".
type specialistsAsk struct {
	run, provider, rerank string
	teachers              string // with these, only they are measured
	ready                 string // with this server, only its models are
	wait                  time.Duration
	maxUSD, allUSD        float64
	pause                 time.Duration // before a request is tried again
	namesOnly             bool
}

// specialistsCmd measures what methods made for one task find in the texts of
// a trial of models: topics by vectors and by a reranker, names by our own
// list. Counts only.
func specialistsCmd(args []string) error {
	c := specialistsAsk{pause: 2 * time.Second}
	fs := flag.NewFlagSet("specialists", flag.ExitOnError)
	fs.StringVar(&c.run, "run", "", `the trial whose texts are measured ("sb-analysis models ask --run")`)
	fs.StringVar(&c.provider, "provider", "deepinfra", "where the vectors and the rerankers come from (analysis.providers)")
	fs.StringVar(&c.rerank, "rerank", "Qwen/Qwen3-Reranker-0.6B,Qwen/Qwen3-Reranker-4B", `the rerankers, comma-separated; "" for none`)
	fs.StringVar(&c.teachers, "teachers", "", "measure only these open models instead, MODEL[@EFFORT],...: each names the topics, and nothing else, of every text (could one teach a small model of our own?)")
	fs.StringVar(&c.ready, "ready", "", "measure only the ready-made topic classifiers of this server of ours (deploy/topics) instead: its URL")
	fs.DurationVar(&c.wait, "wait", 10*time.Minute, "how long to wait for that server")
	fs.BoolVar(&c.namesOnly, "names-only", false, "measure only our list of names, which costs nothing")
	fs.Float64Var(&c.maxUSD, "max-usd", 1, "the run stops once it has cost this much")
	fs.Float64Var(&c.allUSD, "all-usd", 15, "what all trials together may cost")
	return withApp("specialists", args, fs, func(ctx context.Context, a *app.App) error {
		if err := a.RefreshTaxonomy(ctx); err != nil {
			return err
		}
		if err := a.RefreshEntities(ctx); err != nil {
			return err
		}
		return c.measure(ctx, a.Pipeline, os.Stdout)
	})
}

// whatReranker tells a reranker what fits.
const whatReranker = "The query is a social media post or comment from Iraq, the document a topic. Judge whether the text is about the topic, said directly or only implied"

func (c specialistsAsk) measure(ctx context.Context, p *pipeline.Pipeline, w io.Writer) error {
	if c.run == "" || c.maxUSD <= 0 && !c.namesOnly {
		return errors.New("--run names a trial of models, and --max-usd is above 0")
	}
	if c.ready != "" && (c.teachers != "" || c.namesOnly) || c.teachers != "" && c.namesOnly {
		return errors.New("--names-only, --teachers and --ready are each a run of its own")
	}
	if c.namesOnly {
		return c.names(ctx, p, w)
	}
	pc, ok := p.Cfg.Providers[c.provider]
	if !ok || pc.Kind != "openai_compat" || pc.BaseURL == "" {
		return fmt.Errorf("provider %q isn't set up, or isn't an openai_compat one", c.provider)
	}
	if c.teachers != "" {
		return c.teach(ctx, p, pc, w)
	}
	v := p.Cfg.Vectors
	hc := &http.Client{Timeout: 2 * time.Minute}
	t := &specialists.Trial{P: p, Run: c.run, Model: v.Model, StoredDims: v.CommentDims, MaxUSD: c.maxUSD, Pause: c.pause,
		Vectors: func(ctx context.Context, instruct string, texts []string) ([][]float32, int, error) {
			e := embed.OpenAI{BaseURL: pc.BaseURL, APIKey: pc.APIKey, Model: v.Model, Dims: v.Dims, Bytes: true, HTTP: hc}
			if instruct != "" {
				e.Prefix = "Instruct: " + instruct + "\nQuery:"
			}
			return e.Embed(ctx, texts)
		}}
	models := []string{v.Model}
	for m := range strings.SplitSeq(c.rerank, ",") {
		if m = strings.TrimSpace(m); m != "" && c.ready == "" {
			models = append(models, m)
			t.Rerankers = append(t.Rerankers, &embed.Reranker{BaseURL: pc.BaseURL, APIKey: pc.APIKey, Model: m, Instruct: whatReranker, HTTP: hc})
		}
	}
	for _, m := range models {
		if !p.Pricing.Known(m) {
			return fmt.Errorf("no price for %q in analysis.pricing", m)
		}
	}
	texts, err := t.Texts(ctx)
	if err != nil {
		return err
	}
	usd, spent, err := t.Expected(ctx, texts)
	if err != nil {
		return err
	}
	// What it may cost, not what is expected, must fit: the run ends there.
	if most := min(usd, c.maxUSD); spent+most > c.allUSD {
		return fmt.Errorf("about $%.2f, and all trials so far cost $%.2f: above --all-usd %.2f", most, spent, c.allUSD)
	}
	measure := t.Measure
	if c.ready != "" {
		server := &specialists.Ready{URL: c.ready, HTTP: &http.Client{Timeout: 20 * time.Minute}}
		models, err := server.Wait(ctx, c.wait) // before anything is paid
		if err != nil {
			return err
		}
		measure = func(ctx context.Context, texts []specialists.Text) (*specialists.Report, error) {
			return t.ReadyMade(ctx, server, models, texts)
		}
	}
	// Lines are numbered and say all they are about: a log may sort them.
	o := &numbered{ew: ew{w: w}}
	o.line("run %s: expected cost at most about $%.2f, and it stops at $%.2f; all trials so far $%.2f of $%.2f", c.run, usd, c.maxUSD, spent, c.allUSD)
	r, err := measure(ctx, texts)
	if r != nil {
		writeSpecialists(o, r, texts)
	}
	o.line("cost of this run: $%.3f", t.Spent())
	return errors.Join(err, o.err)
}

// names measures our list alone: nobody outside is asked.
func (c specialistsAsk) names(ctx context.Context, p *pipeline.Pipeline, w io.Writer) error {
	t := &specialists.Trial{P: p, Run: c.run}
	texts, err := t.Texts(ctx)
	if err != nil {
		return err
	}
	r, err := t.Measure(ctx, texts)
	if err != nil {
		return err
	}
	o := &numbered{ew: ew{w: w}}
	o.line("run %s: only the names, at no cost", c.run)
	writeSpecialists(o, r, texts)
	return o.err
}

// numbered writes lines with their number in front.
type numbered struct {
	ew
	n int
}

func (n *numbered) line(format string, a ...any) {
	n.n++
	n.printf("%03d  "+format+"\n", append([]any{n.n}, a...)...)
}

func writeSpecialists(o *numbered, r *specialists.Report, texts []specialists.Text) {
	kinds := map[string]int{}
	for _, x := range texts {
		for _, k := range []string{specialists.Posts, specialists.Comments, specialists.Nameless} {
			if x.Is(k) {
				kinds[k]++
			}
		}
	}
	o.line("%d texts that today's model read twice (%d posts, %d comments; %d comments without a name in both readings); %d topics without \"other\", %d names on our list", len(texts),
		kinds[specialists.Posts], kinds[specialists.Comments], kinds[specialists.Nameless], r.Topics, r.Names)
	pc := func(x float64) string { return fmt.Sprintf("%.1f%%", 100*x) }
	of := func(n, all int) string { return pc(float64(n) / float64(max(all, 1))) }
	shares := func(xs [len(specialists.Near)]float64) string {
		out := make([]string, len(xs))
		for i, x := range xs {
			out[i] = pc(x)
		}
		return strings.Join(out, " / ")
	}
	near := strings.ReplaceAll(strings.Trim(fmt.Sprint(specialists.Near), "[]"), " ", " / ")
	for _, f := range r.Found {
		best := ""
		if f.Best {
			best = " (the rerankers get these)"
		}
		o.line("topics by vectors | %s | %s%s | of %d topics that both readings gave, among the nearest %s: %s | of %d texts, all of these: %s | of %d texts, every topic that either reading gave: %s | of %d topics that only one gave, among the nearest %d: %s",
			f.Kind, f.Way, best, f.Topics, near, shares(f.In), f.Texts, shares(f.All), f.Either, shares(f.Every),
			f.Single, specialists.Near[len(specialists.Near)-1], pc(f.SingleIn))
	}
	share := func(a pipeline.Agreement) string {
		if math.IsInf(a.Margin, 0) { // one request says nothing about chance
			return fmt.Sprintf("%.1f", 100*a.Same)
		}
		return fmt.Sprintf("%.1f ± %.1f", 100*a.Same, 100*a.Margin)
	}
	all := slices.Concat(r.Today, r.Picked)
	for i := 0; i < len(all); {
		x := all[i]
		var parts strings.Builder
		for ; i < len(all) && all[i].Kind == x.Kind && all[i].Way == x.Way; i++ {
			y := all[i]
			parts.WriteString(" | ")
			if y.From > 0 {
				_, _ = fmt.Fprintf(&parts, "of the nearest %d: ", y.From)
			}
			_, _ = fmt.Fprintf(&parts, "one in common %s, all the same %s, an area in common %s, of today's %d topics %s, others besides %d",
				share(y.InCommon), share(y.Same), share(y.Area), y.Given.Today, of(y.Given.Both, y.Given.Today), y.Given.Only)
		}
		o.line("topics beside today's | %s | %s | %d texts%s", x.Kind, x.Way, x.Texts, parts.String())
	}
	for _, l := range r.Listed {
		o.line("topics to choose from | %s | %d texts, %.1f topics each: the nearest and its post's | of %d topics that both readings gave, %s are among them | comments whose post wasn't read: %d",
			l.Kind, l.Texts, l.Each, l.Topics, of(l.In, l.Topics), l.PostUnknown)
	}
	for _, a := range r.Areas {
		o.line("areas beside today's | %s | %s | %d texts | the right area %s", a.Kind, a.Way, a.Texts, share(a.Area))
	}
	for _, s := range r.Scores {
		// Our own server's speed; the others are asked for many texts at once.
		if r.Listed != nil && s.Kind != specialists.Nameless {
			o.line("speed | %s | %s | %d texts, %.1f a second", s.Kind, s.Model, s.Texts, 1/max(s.Took.Seconds(), 1e-6))
		}
		if s.Pairs == 0 { // it has answers of its own
			continue
		}
		o.line("scores | %s | %s | %d texts, %d pairs, %.1f s a text | topics both readings gave: %.2f / %.2f / %.2f | topics neither gave: %.2f / %.2f / %.2f (lower tenth / middle / upper tenth)",
			s.Kind, s.Model, s.Texts, s.Pairs, s.Took.Seconds(), s.Both[0], s.Both[1], s.Both[2], s.None[0], s.None[1], s.None[2])
	}
	for _, f := range r.Failed {
		o.line("gave up | %s", f)
	}
	for _, n := range r.ByCode {
		o.line("names | %s | %d texts | of %d names on our list that both readings gave, code finds in the text %s by a clear name and %s by an ambiguous one; only around it %s; nowhere %s",
			n.Kind, n.Texts, n.Both, of(n.Clear, n.Both), of(n.Unsure, n.Both), of(n.Around, n.Both), of(n.Nowhere, n.Both))
		for _, b := range n.Beyond {
			o.line("names | %s | both readings gave it, the text hasn't the name | %s: %d only around the text, %d nowhere", n.Kind, b.Type, b.Around, b.Nowhere)
		}
		o.line("names | %s | code finds %d by a clear name: %d of them one reading gave, %d neither | %d by an ambiguous one: %d one reading, %d neither",
			n.Kind, n.ClearAll, n.ClearOne, n.ClearNone, n.UnsureAll, n.UnsureOne, n.UnsureNone)
		for _, l := range n.Left {
			o.line("names | %s | clear finds that neither reading gave | %s: %d of %d", n.Kind, l.What, l.None, l.All)
		}
		o.line("names | %s | clear finds that neither reading gave | %d different names, the ten most frequent are %d of the %d", n.Kind, n.Different, n.Ten, n.ClearNone)
		o.line("names | %s | names of our list in today's first reading: %d", n.Kind, n.Given)
		o.line("names | %s | names that both readings gave and our list doesn't have: %d", n.Kind, n.OffList)
		o.line("names | %s | all the same as today's first reading: today's again %s | code, clear names %s | code, all it finds %s", n.Kind, share(n.Again), share(n.ListClear), share(n.ListAll))
		o.line("names | %s | mood toward the names both gave: the same as the whole text's %s, the same in both readings %s", n.Kind, of(n.MoodAsText, n.Both), of(n.MoodAgain, n.Both))
	}
}
