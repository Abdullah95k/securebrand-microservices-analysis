package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/embed"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/eval"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

const (
	vectorLetters = 40   // a text compared has at least so many letters
	vectorBatch   = 512  // texts in a request to our own server
	vectorCut     = 1500 // and is cut after so many, as a long one is for its vector
	halvesFrom    = 400  // a post is long enough to be halved
	perSource     = 5    // texts of one page or account in a set
)

// urls are the addresses of our own vector servers.
type urls []string

func (u *urls) String() string     { return strings.Join(*u, ",") }
func (u *urls) Set(s string) error { *u = append(*u, s); return nil }

// lengths are how many values of a vector are kept, the most first.
type lengths []int

func (l *lengths) String() string {
	return strings.Trim(strings.ReplaceAll(fmt.Sprint([]int(*l)), " ", ","), "[]")
}

func (l *lengths) Set(s string) error {
	*l = nil
	for part := range strings.SplitSeq(s, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || n < 1 {
			return fmt.Errorf("%q: want numbers of values, as 1024,512", s)
		}
		*l = append(*l, n)
	}
	slices.SortFunc(*l, func(a, b int) int { return b - a })
	*l = slices.Compact(*l)
	return nil
}

// vectorCheck is "vectors check": our own vector servers, and the outside
// model unless oursOnly, on the same texts of ours
// (docs/design/text-vectors.md).
type vectorCheck struct {
	questions, texts int
	urls             urls
	oursOnly         bool
	values           lengths
	provider, model  string
	queryPrefix      string
	batch, atOnce    int
	maxUSD           float64
	wait             time.Duration
}

// rated is a model of the check with its vectors of the texts to be found
// and of the questions.
type rated struct {
	name             string
	texts, questions map[string][]float32
}

// vectorsCmd runs "vectors check", which pays the outside model for the texts
// of the sample, inside the day's budget (nothing with --ours-only), or "vectors speed", which asks our
// own server only and costs nothing. Both keep no vector and print counts
// only.
func vectorsCmd(args []string) error {
	if len(args) > 0 && args[0] == "speed" {
		fs := flag.NewFlagSet("vectors speed", flag.ExitOnError)
		var c vectorSpeed
		fs.StringVar(&c.url, "url", "", "our own vector server")
		fs.IntVar(&c.texts, "texts", 3000, "comments to send, and a third as many posts")
		fs.IntVar(&c.batch, "batch", vectorBatch, "texts in a request")
		fs.DurationVar(&c.wait, "wait", 10*time.Minute, "wait so long for the server to start")
		return withApp("vectors", args[1:], fs, func(ctx context.Context, a *app.App) error { return c.run(ctx, a, os.Stdout) })
	}
	if len(args) == 0 || args[0] != "check" {
		return errors.New("usage: sb-analysis vectors check --url http://localhost:8080 [--url ...] [--ours-only] [--values 1024,512] [--questions 1500] [--texts 4000] [--max-usd 0.5]\n" +
			"           [--provider openai] [--model text-embedding-3-large] [--query-prefix ...] [--batch 128] [--at-once 1]\n" +
			"       sb-analysis vectors speed --url http://localhost:8080 [--texts 3000] [--batch 512]")
	}
	fs := flag.NewFlagSet("vectors check", flag.ExitOnError)
	c := vectorCheck{values: lengths{1024, 512}}
	fs.IntVar(&c.questions, "questions", 1500, "questions in each of the three sets")
	fs.IntVar(&c.texts, "texts", 4000, "posts among which a picture's text and a comment look for theirs")
	fs.Var(&c.urls, "url", "our own vector server; again for each model more")
	fs.BoolVar(&c.oursOnly, "ours-only", false, "leave the outside model out and pay nothing: the others are compared with the first --url")
	fs.Var(&c.values, "values", "how many values of a vector are kept, each compared by itself")
	fs.StringVar(&c.provider, "provider", "openai", "the outside model's provider in analysis.providers")
	fs.StringVar(&c.model, "model", "text-embedding-3-large", "the outside model")
	fs.StringVar(&c.queryPrefix, "query-prefix", "", "what the outside model wants in front of a search, as its page says; texts to be found go without it")
	fs.IntVar(&c.batch, "batch", 128, "texts in a request to the outside model")
	fs.IntVar(&c.atOnce, "at-once", 1, "requests to the outside model side by side")
	fs.Float64Var(&c.maxUSD, "max-usd", 0.5, "refuse to start, or stop, above this cost")
	fs.DurationVar(&c.wait, "wait", 10*time.Minute, "wait so long for our own server to start")
	return withApp("vectors", args[1:], fs, func(ctx context.Context, a *app.App) error { return c.run(ctx, a, os.Stdout) })
}

func (c *vectorCheck) run(ctx context.Context, a *app.App, w io.Writer) error {
	if len(c.urls) == 0 || c.questions < 1 || c.texts < 1 || len(c.values) == 0 || (!c.oursOnly && c.maxUSD <= 0) {
		return errors.New("--url is needed, and --questions, --texts and --max-usd above 0")
	}
	if c.oursOnly {
		sets, err := c.sample(ctx, a)
		if err != nil {
			return err
		}
		ours, err := c.askOurs(ctx, w, sets)
		if err != nil {
			return err
		}
		return compareVectors(w, sets, ours, c.values)
	}
	if c.batch < 1 || c.atOnce < 1 {
		return errors.New("--batch and --at-once are above 0")
	}
	pc, ok := a.Cfg.Analysis.Providers[c.provider]
	if !ok || pc.APIKey == "" {
		return fmt.Errorf("provider %q isn't set up, or has no key", c.provider)
	}
	pricing := provider.Pricing(a.Cfg.Analysis.Pricing)
	if !pricing.Known(c.model) {
		return fmt.Errorf("no price for %q in analysis.pricing", c.model)
	}
	sets, err := c.sample(ctx, a)
	if err != nil {
		return err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = c.atOnce
	client := embed.OpenAI{BaseURL: pc.BaseURL, APIKey: pc.APIKey, Model: c.model, Dims: slices.Max(c.values),
		HTTP: &http.Client{Timeout: 2 * time.Minute, Transport: transport}}
	b := &bill{store: a.Store, pricing: pricing, provider: c.provider, model: c.model, maxUSD: c.maxUSD}
	outside := asked{name: c.model, from: c.model, stored: &paid{b, client}, batch: c.batch, atOnce: c.atOnce}
	if c.queryPrefix != "" {
		client.Prefix = c.queryPrefix
		outside.searches = &paid{b, client}
	}
	stored, searches := outside.texts(sets)
	n := letters(stored) + letters(searches) + len(searches)*utf8.RuneCountInString(c.queryPrefix)
	est := b.cost(n)
	_, _ = fmt.Fprintf(w, "%d texts, %d letters: about $%.3f with %s\n", len(stored)+len(searches), n, est, c.model)
	if est > c.maxUSD {
		return fmt.Errorf("about $%.3f, above --max-usd %.2f: fewer texts, or a higher limit", est, c.maxUSD)
	}
	if ok, err := a.Pipeline.Budget.Allow(ctx, core.RouteEmbed, est, false); err != nil {
		return err
	} else if !ok {
		return errors.New("the day's budget has no room for it now: run it again later")
	}

	// Ours first: if one fails, nothing was paid.
	ours, err := c.askOurs(ctx, w, sets)
	if err != nil {
		return err
	}
	theirs, err := outside.ask(ctx, w, sets)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(w, "%s: $%.3f paid; its vectors have %d values and a length of %.4f to %.4f\n", c.model, b.usd, slices.Max(c.values), b.shortest, b.longest)
	asBytes := client
	asBytes.Prefix, asBytes.Bytes = "", true
	_, _ = fmt.Fprintf(w, "%s: vectors as bytes (base64): %s\n", c.model, tryBytes(ctx, &paid{b, asBytes}, stored[:min(8, len(stored))], theirs.texts))
	return compareVectors(w, sets, append([]rated{theirs}, ours...), c.values)
}

// tryBytes asks for the vectors of a few texts again, as bytes, and says
// whether they are the ones that came as numbers.
func tryBytes(ctx context.Context, e embed.Embedder, texts []string, have map[string][]float32) string {
	vecs, _, err := e.Embed(ctx, texts)
	if err != nil {
		return "no, " + err.Error()
	}
	for i, t := range texts {
		var dot float64
		for k, x := range vecs[i] {
			dot += float64(x) * float64(have[t][k])
		}
		if dot < 0.999*norm(vecs[i])*norm(have[t]) {
			return "yes, but not the same ones"
		}
	}
	return "yes, the same ones"
}

// bill is what the outside model was asked in the check, by any number of
// requests side by side: the money, inside maxUSD, and how it answered.
type bill struct {
	store           *store.Store
	pricing         provider.Pricing
	provider, model string
	maxUSD          float64

	mu                sync.Mutex
	usd, underWay     float64 // paid, and set aside for requests not answered yet
	shortest, longest float64 // length of a vector
	part              answers
}

// answers are how the outside model answered a part of the texts.
type answers struct {
	tokens, refused, failed int
	took                    []time.Duration
}

// cost of texts of so many letters: about 0.71 tokens a letter in our texts
// (27 December), so a little over.
func (b *bill) cost(letters int) float64 {
	return b.pricing.Cost(b.model, provider.Usage{InputTokens: letters * 4 / 5}, false)
}

// paid asks the outside model for vectors, on the bill.
type paid struct {
	bill   *bill
	client embed.OpenAI
}

func (p *paid) Embed(ctx context.Context, texts []string) ([][]float32, int, error) {
	b := p.bill
	est := b.cost(letters(texts) + len(texts)*utf8.RuneCountInString(p.client.Prefix))
	b.mu.Lock()
	if b.usd+b.underWay+est > b.maxUSD {
		defer b.mu.Unlock()
		return nil, 0, errStop{fmt.Errorf("$%.3f paid, and the next request could go above --max-usd %.2f", b.usd, b.maxUSD)}
	}
	b.underWay += est
	b.mu.Unlock()

	start := time.Now()
	vecs, tokens, err := p.client.Embed(ctx, texts)
	took := time.Since(start)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.underWay -= est
	b.part.took = append(b.part.took, took)
	if err != nil {
		var se *embed.StatusError
		switch {
		case !errors.As(err, &se):
			b.part.failed++
		case se.Status == http.StatusTooManyRequests:
			b.part.refused++
		case se.Status/100 == 4 && se.Status != http.StatusRequestTimeout:
			return nil, 0, errStop{err} // a wrong key or request stays wrong
		default:
			b.part.failed++
		}
		return nil, 0, err
	}
	usd := b.pricing.Cost(b.model, provider.Usage{InputTokens: tokens}, false)
	b.usd += usd
	b.part.tokens += tokens
	if err := b.store.RecordCall(context.WithoutCancel(ctx), store.RequestRow{ID: uuid.New(), Route: core.RouteEmbed, Lane: core.LaneRealtime,
		Provider: b.provider, Model: b.model, ContentIDs: []string{}, EstCostUSD: est},
		store.RequestOutcome{Usage: [4]int{tokens, 0, 0, 0}, CostUSD: usd, LatencyMS: int(took.Milliseconds())}); err != nil {
		return nil, 0, errStop{err}
	}
	for _, v := range vecs {
		if len(v) != p.client.Dims {
			return nil, 0, errStop{fmt.Errorf("a vector of %d values, asked for %d", len(v), p.client.Dims)}
		}
		n := norm(v)
		if b.longest == 0 || n < b.shortest {
			b.shortest = n
		}
		b.longest = max(b.longest, n)
	}
	return vecs, tokens, nil
}

// said tells how the part's requests were answered and begins the next part.
func (b *bill) said(took time.Duration) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.part
	b.part = answers{}
	slices.Sort(p.took)
	return fmt.Sprintf(", %.0f tokens a second; %d requests, %d refused as too many (429), %d failed otherwise; an answer took %.2f s in the middle, %.2f s at most",
		float64(p.tokens)/took.Seconds(), len(p.took), p.refused, p.failed, p.took[len(p.took)/2].Seconds(), p.took[len(p.took)-1].Seconds())
}

func norm(v []float32) float64 {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	return math.Sqrt(sum)
}

// askOurs asks each of our own servers for the sets' texts, one server after
// the other, and prints how fast each was.
func (c *vectorCheck) askOurs(ctx context.Context, w io.Writer, sets []eval.SearchSet) ([]rated, error) {
	var out []rated
	for _, url := range c.urls {
		h, err := waitHealthy(ctx, url, c.wait)
		if err != nil {
			return nil, err
		}
		client := embed.Client{URL: url, HTTP: &http.Client{Timeout: 5 * time.Minute}}
		k := asked{name: cmp.Or(h.Model, "our own"), stored: &client, batch: vectorBatch, atOnce: 1}
		k.from = "our own server, " + k.name
		if h.Queries {
			searches := client
			searches.Queries = true
			k.searches = &searches
		}
		m, err := k.ask(ctx, w, sets)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// asked is a model to be asked for vectors, and how.
type asked struct {
	name, from    string         // from: whose error it is
	stored        embed.Embedder // the texts to be found
	searches      embed.Embedder // the questions; nil: as the texts
	batch, atOnce int            // texts in a request, requests side by side
}

// texts are the texts to ask for: those to be found and the questions, or
// all of them together if the model treats them alike.
func (k asked) texts(sets []eval.SearchSet) (stored, searches []string) {
	if k.searches == nil {
		return distinctTexts(sets), nil
	}
	return distinctTexts(only(sets, true)), distinctTexts(only(sets, false))
}

func (k asked) ask(ctx context.Context, w io.Writer, sets []eval.SearchSet) (rated, error) {
	m := rated{name: k.name}
	stored, searches := k.texts(sets)
	var err error
	if m.texts, err = k.sorted(ctx, w, k.stored, k.name, stored); err != nil {
		return m, err
	}
	m.questions = m.texts
	if k.searches != nil {
		m.questions, err = k.sorted(ctx, w, k.searches, k.name+", as searches", searches)
	}
	return m, err
}

// only leaves the texts to be found, or the questions, in the sets.
func only(sets []eval.SearchSet, texts bool) []eval.SearchSet {
	out := make([]eval.SearchSet, len(sets))
	for i, s := range sets {
		if texts {
			out[i].Texts = s.Texts
		} else {
			out[i].Questions = s.Questions
		}
	}
	return out
}

// sorted asks for the texts' vectors as the job that makes them all will,
// sorted by length, and prints the speed for short and for longer ones.
func (k asked) sorted(ctx context.Context, w io.Writer, e embed.Embedder, name string, texts []string) (map[string][]float32, error) {
	vecs := map[string][]float32{}
	var mu sync.Mutex
	texts = byLength(texts)
	short := sort.Search(len(texts), func(i int) bool { return utf8.RuneCountInString(texts[i]) > 100 })
	for _, part := range []struct {
		name  string
		texts []string
	}{{"up to 100 letters", texts[:short]}, {"longer", texts[short:]}} {
		if len(part.texts) == 0 {
			continue
		}
		start := time.Now()
		if err := eachBatch(ctx, part.texts, k.batch, k.atOnce, func(ts []string) error {
			v, _, err := e.Embed(ctx, ts)
			if err != nil {
				return err
			}
			mu.Lock()
			defer mu.Unlock()
			return keep(vecs, ts, v)
		}); err != nil {
			return nil, fmt.Errorf("%s: %w", k.from, err)
		}
		took := time.Since(start)
		more := ""
		if p, ok := e.(*paid); ok {
			more = p.bill.said(took)
		}
		_, _ = fmt.Fprintf(w, "%s, texts %s: %s%s\n", name, part.name, pace(part.texts, took), more)
	}
	return vecs, nil
}

// byLength sorts a copy of the texts by their letters.
func byLength(texts []string) []string {
	out := slices.Clone(texts)
	slices.SortStableFunc(out, func(a, b string) int { return utf8.RuneCountInString(a) - utf8.RuneCountInString(b) })
	return out
}

// pace says how many texts, how long and how fast.
func pace(texts []string, took time.Duration) string {
	return fmt.Sprintf("%d (%d letters each on average), %.1f a second", len(texts), letters(texts)/len(texts), float64(len(texts))/took.Seconds())
}

// letters counts the letters of all the texts.
func letters(texts []string) (n int) {
	for _, t := range texts {
		n += utf8.RuneCountInString(t)
	}
	return n
}

// vectorSpeed is "vectors speed": how many of our texts our own server takes
// in a second. It costs nothing.
type vectorSpeed struct {
	url          string
	texts, batch int
	wait         time.Duration
}

// run sends stored comments and posts as they come, short ones too, each text
// once.
func (c *vectorSpeed) run(ctx context.Context, a *app.App, w io.Writer) error {
	if c.url == "" || c.texts < 1 || c.batch < 1 {
		return errors.New("--url is needed, and --texts and --batch above 0")
	}
	items, err := a.Store.SampleItems(ctx, 20*c.texts, 2)
	if err != nil {
		return err
	}
	var comments, posts []string
	seen := map[string]bool{}
	for _, it := range items {
		t := textnorm.Truncate(a.Pipeline.Outbound(it.Text, it.Spans, 0), vectorCut)
		if n := textnorm.Normalize(t); seen[n] || !strings.ContainsFunc(t, unicode.IsLetter) {
			continue
		} else {
			seen[n] = true
		}
		if it.Kind == core.KindPost {
			if len(posts) < max(1, c.texts/3) {
				posts = append(posts, t)
			}
		} else if len(comments) < c.texts {
			comments = append(comments, t)
		}
	}
	if _, err := waitHealthy(ctx, c.url, c.wait); err != nil {
		return err
	}
	ours := &embed.Client{URL: c.url, HTTP: &http.Client{Timeout: 5 * time.Minute}}
	return errors.Join(c.measure(ctx, w, ours, "comments", comments), c.measure(ctx, w, ours, "posts", posts))
}

// measure sends the texts and prints how fast they went.
func (c *vectorSpeed) measure(ctx context.Context, w io.Writer, ours *embed.Client, name string, texts []string) error {
	if len(texts) == 0 {
		_, err := fmt.Fprintf(w, "%s: none stored\n", name)
		return err
	}
	// By length, as the job sends a page of them: texts of one length go
	// through the model together.
	start := time.Now()
	if err := eachBatch(ctx, byLength(texts), c.batch, 1, func(ts []string) error {
		_, _, err := ours.Embed(ctx, ts)
		return err
	}); err != nil {
		return fmt.Errorf("%s: our own server: %w", name, err)
	}
	_, err := fmt.Fprintf(w, "%s: %s, %d a request\n", name, pace(texts, time.Since(start)), c.batch)
	return err
}

// compareVectors prints how often each model puts the right text first, and
// by how much more often than the first of them.
func compareVectors(w io.Writer, sets []eval.SearchSet, models []rated, values []int) error {
	o := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintf(o, "\nset\tquestions\tamong\tvalues (8 bits)\tmodel\tfirst %%\tin the first 10\tpoints more than %s (95%%)\n", models[0].name)
	for _, set := range sets {
		if len(set.Questions) == 0 {
			_, _ = fmt.Fprintf(o, "%s\t0\t%d\t\t\t\t\t\n", set.Name, len(set.Texts))
			continue
		}
		for i, dims := range values {
			var base []int
			for k, m := range models {
				kept := min(dims, len(m.texts[set.Texts[0]]))
				if kept < dims && i > 0 && k > 0 {
					continue // it has no more than was shown above
				}
				cut := func(ts []string, vecs map[string][]float32) [][]int8 {
					out := make([][]int8, len(ts))
					for i, t := range ts {
						out[i] = embed.Short(vecs[t], kept)
					}
					return out
				}
				places := eval.Places(cut(set.Questions, m.questions), cut(set.Texts, m.texts), set.Right)
				more := ""
				if k == 0 {
					base = places
				} else {
					d, ci := eval.FirstMore(base, places)
					more = fmt.Sprintf("%+.1f (%+.1f to %+.1f)", d, ci[0], ci[1])
				}
				_, _ = fmt.Fprintf(o, "%s\t%d\t%d\t%d\t%s\t%.1f\t%.1f\t%s\n", set.Name, len(set.Questions), len(set.Texts), kept, m.name,
					eval.Within(places, 1), eval.Within(places, 10), more)
			}
		}
	}
	if err := o.Flush(); err != nil {
		return err
	}
	_, err := fmt.Fprintln(w, "\nA difference is real when its range leaves out zero.")
	return err
}

// sample makes the three sets from the texts stored: a picture's text looks
// for its post, a comment for its post, and a post's first half for its
// second. Texts are as they may leave the service (analysis.privacy).
func (c *vectorCheck) sample(ctx context.Context, a *app.App) ([]eval.SearchSet, error) {
	pictures, err := a.Store.SamplePictures(ctx, 10*c.questions, vectorLetters)
	if err != nil {
		return nil, err
	}
	items, err := a.Store.SampleItems(ctx, 40*max(c.questions, c.texts/4), vectorLetters)
	if err != nil {
		return nil, err
	}
	out := func(t string, spans []textnorm.Span) string {
		return textnorm.Truncate(a.Pipeline.Outbound(t, spans, 0), vectorCut)
	}

	// Posts: each text once, whoever posted it.
	posts := eval.SearchSet{}
	at := map[string]int{} // a text's place, by its normal form
	add := func(p store.SampledText) int {
		t := out(p.Text, p.Spans)
		n := textnorm.Normalize(t)
		if i, ok := at[n]; ok {
			return i
		}
		at[n] = len(posts.Texts)
		posts.Texts = append(posts.Texts, t)
		return at[n]
	}
	pick := func(name string, from []store.SampledText, question func(store.SampledText) string) eval.SearchSet {
		s := eval.SearchSet{Name: name}
		bySource, asked := map[string]int{}, map[string]bool{}
		for _, p := range from {
			q := textnorm.Truncate(question(p), vectorCut)
			nq := textnorm.Normalize(q)
			if len(s.Questions) == c.questions || bySource[p.SourceID] == perSource || asked[p.ContentID] || asked[nq] ||
				nq == textnorm.Normalize(out(p.Text, p.Spans)) || !hasLetters(q) {
				continue
			}
			bySource[p.SourceID]++
			asked[p.ContentID], asked[nq] = true, true
			s.Questions = append(s.Questions, q)
			s.Right = append(s.Right, add(p))
		}
		return s
	}
	inPicture := pick("text in a picture, its post", pictures, func(p store.SampledText) string { return out(p.Picture, nil) })

	// Comments of the sample, one a post, with that post.
	said := map[string]store.SampledText{}
	var ids []string
	for _, it := range items {
		if it.Kind != core.KindPost && it.ThreadID != "" && said[it.ThreadID].Text == "" && len(ids) < 5*c.questions {
			said[it.ThreadID] = it
			ids = append(ids, it.ThreadID)
		}
	}
	threads, err := a.Store.PostTexts(ctx, ids, vectorLetters)
	if err != nil {
		return nil, err
	}
	comments := pick("comment, its post", threads, func(p store.SampledText) string {
		it := said[p.ContentID]
		return out(it.Text, it.Spans)
	})

	halves := eval.SearchSet{Name: "first half of a post, its second"}
	bySource, seen := map[string]int{}, map[string]bool{}
	for _, it := range items {
		if it.Kind != core.KindPost {
			continue
		}
		if len(posts.Texts) < c.texts {
			add(it)
		}
		t := a.Pipeline.Outbound(it.Text, it.Spans, 0)
		if n := utf8.RuneCountInString(t); n < halvesFrom || n > 2*vectorCut || len(halves.Questions) == c.questions || bySource[it.SourceID] == perSource {
			continue
		}
		first, second := halve(t)
		if n := textnorm.Normalize(second); seen[n] || !hasLetters(first) || !hasLetters(second) {
			continue
		} else {
			seen[n] = true
		}
		bySource[it.SourceID]++
		halves.Right = append(halves.Right, len(halves.Texts))
		halves.Questions, halves.Texts = append(halves.Questions, first), append(halves.Texts, second)
	}
	inPicture.Texts, comments.Texts = posts.Texts, posts.Texts
	return []eval.SearchSet{inPicture, comments, halves}, nil
}

// hasLetters: at least vectorLetters letters, not links, digits and signs.
func hasLetters(s string) bool {
	n := 0
	for _, r := range s {
		if unicode.IsLetter(r) {
			n++
		}
	}
	return n >= vectorLetters
}

// halve cuts a text in two at the space nearest its middle.
func halve(s string) (string, string) {
	r := []rune(s)
	mid := len(r) / 2
	for d := range mid {
		for _, i := range []int{mid - d, mid + d} {
			if i < len(r) && unicode.IsSpace(r[i]) {
				return strings.TrimSpace(string(r[:i])), strings.TrimSpace(string(r[i:]))
			}
		}
	}
	return string(r[:mid]), string(r[mid:])
}

// distinctTexts gives every text of the sets once.
func distinctTexts(sets []eval.SearchSet) (texts []string) {
	seen := map[string]bool{}
	for _, s := range sets {
		for _, t := range slices.Concat(s.Questions, s.Texts) {
			if !seen[t] {
				seen[t] = true
				texts = append(texts, t)
			}
		}
	}
	return texts
}

// errStop is an error that trying again doesn't help.
type errStop struct{ error }

// eachBatch gives the texts to do in batches, atOnce of them side by side,
// and a failed one up to five times. After an error no further batch begins;
// those under way end first, since they may be paid for.
func eachBatch(ctx context.Context, texts []string, size, atOnce int, do func([]string) error) error {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	slots := make(chan struct{}, atOnce)
	var wg sync.WaitGroup
	for part := range slices.Chunk(texts, size) {
		slots <- struct{}{}
		if ctx.Err() != nil {
			break
		}
		wg.Go(func() {
			defer func() { <-slots }()
			if err := again(ctx, part, do); err != nil {
				stop(err)
			}
		})
	}
	wg.Wait()
	return context.Cause(ctx)
}

// again gives the texts to do up to five times, until it succeeds.
func again(ctx context.Context, texts []string, do func([]string) error) (err error) {
	for try := range 5 {
		if try > 0 {
			select {
			case <-ctx.Done():
				return err
			case <-time.After(retryAfter << try):
			}
		}
		if err = do(texts); err == nil || errors.As(err, new(errStop)) {
			break
		}
	}
	return err
}

// retryAfter is half the first wait before a request is tried again; each
// wait is twice the one before.
var retryAfter = time.Second

// keep files the vectors under their texts.
func keep(to map[string][]float32, texts []string, vecs [][]float32) error {
	for i, t := range texts {
		if n := len(vecs[i]); n == 0 || n != len(vecs[0]) || math.IsNaN(float64(vecs[i][0])) {
			return fmt.Errorf("a vector of %d values beside one of %d", n, len(vecs[0]))
		}
		to[t] = vecs[i]
	}
	return nil
}

// serverHealth is what a vector server says of itself (deploy/embed).
type serverHealth struct {
	Model   string `json:"model"`
	Queries bool   `json:"queries"` // it treats searches in a way of their own
}

// waitHealthy waits until our own server answers.
func waitHealthy(ctx context.Context, url string, wait time.Duration) (serverHealth, error) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	var h serverHealth
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(url, "/")+"/health", nil)
		if err != nil {
			return h, err
		}
		if resp, err := http.DefaultClient.Do(req); err == nil {
			// Another server's answer may say nothing of a model.
			_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&h)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return h, nil
			}
		}
		select {
		case <-ctx.Done():
			return h, errors.New("our own server didn't start in time")
		case <-time.After(time.Second):
		}
	}
}
