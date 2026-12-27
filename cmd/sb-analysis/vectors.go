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
	vectorCut     = 1500 // and is cut after so many, as a long one is for its vector
	halvesFrom    = 400  // a post is long enough to be halved
	perSource     = 5    // texts of one page or account in a set
)

// vectorLengths are the lengths compared: posts and pictures, and comments.
var vectorLengths = []int{1024, 512}

// vectorCheck is "vectors check": our own vector server against the outside
// model on our own texts (docs/design/text-vectors.md).
type vectorCheck struct {
	questions, texts int
	url              string
	provider, model  string
	maxUSD           float64
	wait             time.Duration
}

// vectorsCmd runs "vectors check", which pays the outside model for the texts
// of the sample, inside the day's budget, or "vectors speed", which asks our
// own server only and costs nothing. Both keep no vector and print counts
// only.
func vectorsCmd(args []string) error {
	if len(args) > 0 && args[0] == "speed" {
		fs := flag.NewFlagSet("vectors speed", flag.ExitOnError)
		var c vectorSpeed
		fs.StringVar(&c.url, "url", "", "our own vector server")
		fs.IntVar(&c.texts, "texts", 3000, "comments to send, and a third as many posts")
		fs.IntVar(&c.batch, "batch", 512, "texts in a request")
		fs.DurationVar(&c.wait, "wait", 10*time.Minute, "wait so long for the server to start")
		return withApp("vectors", args[1:], fs, func(ctx context.Context, a *app.App) error { return c.run(ctx, a, os.Stdout) })
	}
	if len(args) == 0 || args[0] != "check" {
		return errors.New("usage: sb-analysis vectors check --url http://localhost:8080 [--questions 1500] [--texts 4000] [--max-usd 0.5]\n" +
			"       sb-analysis vectors speed --url http://localhost:8080 [--texts 3000] [--batch 512]")
	}
	fs := flag.NewFlagSet("vectors check", flag.ExitOnError)
	var c vectorCheck
	fs.IntVar(&c.questions, "questions", 1500, "questions in each of the three sets")
	fs.IntVar(&c.texts, "texts", 4000, "posts among which a picture's text and a comment look for theirs")
	fs.StringVar(&c.url, "url", "", "our own vector server")
	fs.StringVar(&c.provider, "provider", "openai", "the outside model's provider in analysis.providers")
	fs.StringVar(&c.model, "model", "text-embedding-3-large", "the outside model")
	fs.Float64Var(&c.maxUSD, "max-usd", 0.5, "refuse to start, or stop, above this cost")
	fs.DurationVar(&c.wait, "wait", 10*time.Minute, "wait so long for our own server to start")
	return withApp("vectors", args[1:], fs, func(ctx context.Context, a *app.App) error { return c.run(ctx, a, os.Stdout) })
}

func (c *vectorCheck) run(ctx context.Context, a *app.App, w io.Writer) error {
	if c.url == "" || c.questions < 1 || c.texts < 1 || c.maxUSD <= 0 {
		return errors.New("--url is needed, and --questions, --texts and --max-usd above 0")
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
	texts, letters := distinctTexts(sets)
	// About 0.71 tokens a letter in our texts (27 December), so a little over.
	cost := func(letters int) float64 {
		return pricing.Cost(c.model, provider.Usage{InputTokens: letters * 4 / 5}, false)
	}
	est := cost(letters)
	_, _ = fmt.Fprintf(w, "%d texts, %d letters: about $%.2f with %s\n", len(texts), letters, est, c.model)
	if est > c.maxUSD {
		return fmt.Errorf("about $%.2f, above --max-usd %.2f: fewer texts, or a higher limit", est, c.maxUSD)
	}
	if ok, err := a.Pipeline.Budget.Allow(ctx, core.RouteEmbed, est, false); err != nil {
		return err
	} else if !ok {
		return errors.New("the day's budget has no room for it now: run it again later")
	}

	// Ours first: if it fails, nothing was paid.
	if err := waitHealthy(ctx, c.url, c.wait); err != nil {
		return err
	}
	ours := &embed.Client{URL: c.url, HTTP: &http.Client{Timeout: 5 * time.Minute}}
	vecs := [2]map[string][]float32{{}, {}} // the outside model's, ours
	short, long := []string{}, []string{}
	for _, t := range texts {
		if utf8.RuneCountInString(t) <= 100 {
			short = append(short, t)
		} else {
			long = append(long, t)
		}
	}
	for _, part := range []struct {
		name  string
		texts []string
	}{{"up to 100 letters", short}, {"longer", long}} {
		if len(part.texts) == 0 {
			continue
		}
		start := time.Now()
		if err := eachBatch(ctx, part.texts, 64, func(ts []string) error {
			v, _, err := ours.Embed(ctx, ts)
			return keep(vecs[1], ts, v, err)
		}); err != nil {
			return fmt.Errorf("our own server: %w", err)
		}
		n := 0
		for _, t := range part.texts {
			n += utf8.RuneCountInString(t)
		}
		_, _ = fmt.Fprintf(w, "our own server, texts %s: %d (%d letters each on average), %.1f a second\n",
			part.name, len(part.texts), n/len(part.texts), float64(len(part.texts))/time.Since(start).Seconds())
	}

	outside := &embed.OpenAI{BaseURL: pc.BaseURL, APIKey: pc.APIKey, Model: c.model, Dims: vectorLengths[0], HTTP: &http.Client{Timeout: 2 * time.Minute}}
	var paid float64
	if err := eachBatch(ctx, texts, 128, func(ts []string) error {
		n := 0
		for _, t := range ts {
			n += utf8.RuneCountInString(t)
		}
		if paid+cost(n) > c.maxUSD {
			return errStop{fmt.Errorf("$%.2f paid, and the next request would go above --max-usd %.2f", paid, c.maxUSD)}
		}
		start := time.Now()
		v, tokens, err := outside.Embed(ctx, ts)
		if err != nil {
			return err
		}
		usd := pricing.Cost(c.model, provider.Usage{InputTokens: tokens}, false)
		paid += usd
		if err := a.Store.RecordCall(context.WithoutCancel(ctx), store.RequestRow{ID: uuid.New(), Route: core.RouteEmbed, Lane: core.LaneRealtime,
			Provider: c.provider, Model: c.model, ContentIDs: []string{}, EstCostUSD: cost(n)},
			store.RequestOutcome{Usage: [4]int{tokens, 0, 0, 0}, CostUSD: usd, LatencyMS: int(time.Since(start).Milliseconds())}); err != nil {
			return errStop{err}
		}
		return keep(vecs[0], ts, v, nil)
	}); err != nil {
		return fmt.Errorf("%s: %w", c.model, err)
	}
	_, _ = fmt.Fprintf(w, "%s: $%.3f paid\n\n", c.model, paid)
	return compareVectors(w, sets, vecs, c.model)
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
	if err := waitHealthy(ctx, c.url, c.wait); err != nil {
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
	letters := 0
	for _, t := range texts {
		letters += utf8.RuneCountInString(t)
	}
	// By length, as the job sends a page of them: texts of one length go
	// through the model together.
	slices.SortFunc(texts, func(a, b string) int { return len(a) - len(b) })
	start := time.Now()
	if err := eachBatch(ctx, texts, c.batch, func(ts []string) error {
		_, _, err := ours.Embed(ctx, ts)
		return err
	}); err != nil {
		return fmt.Errorf("%s: our own server: %w", name, err)
	}
	took := time.Since(start).Seconds()
	_, err := fmt.Fprintf(w, "%s: %d (%d letters each on average), %d a request: %.1f a second, %.0f letters a second\n",
		name, len(texts), letters/len(texts), c.batch, float64(len(texts))/took, float64(letters)/took)
	return err
}

// compareVectors prints how often each model puts the right text first.
func compareVectors(w io.Writer, sets []eval.SearchSet, vecs [2]map[string][]float32, model string) error {
	o := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintf(o, "set\tquestions\tamong\tvalues (8 bits)\t%s: first %%\tin the first 10\tours: first %%\tin the first 10\tours, points more (95%%)\n", model)
	for _, set := range sets {
		if len(set.Questions) == 0 {
			_, _ = fmt.Fprintf(o, "%s\t0\t%d\t\t\t\t\t\t\n", set.Name, len(set.Texts))
			continue
		}
		for _, dims := range vectorLengths {
			var places [2][]int
			for m := range vecs {
				cut := func(ts []string) [][]int8 {
					out := make([][]int8, len(ts))
					for i, t := range ts {
						out[i] = eval.Short(vecs[m][t], dims)
					}
					return out
				}
				places[m] = eval.Places(cut(set.Questions), cut(set.Texts), set.Right)
			}
			more, ci := eval.FirstMore(places[0], places[1])
			_, _ = fmt.Fprintf(o, "%s\t%d\t%d\t%d\t%.1f\t%.1f\t%.1f\t%.1f\t%+.1f (%+.1f to %+.1f)\n", set.Name, len(set.Questions), len(set.Texts), dims,
				eval.Within(places[0], 1), eval.Within(places[0], 10), eval.Within(places[1], 1), eval.Within(places[1], 10), more, ci[0], ci[1])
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

// distinctTexts gives every text of the sets once, and their letters in all.
func distinctTexts(sets []eval.SearchSet) (texts []string, letters int) {
	seen := map[string]bool{}
	for _, s := range sets {
		for _, t := range slices.Concat(s.Questions, s.Texts) {
			if !seen[t] {
				seen[t] = true
				texts = append(texts, t)
				letters += utf8.RuneCountInString(t)
			}
		}
	}
	return texts, letters
}

// errStop is an error that trying again doesn't help.
type errStop struct{ error }

// eachBatch gives the texts to do in batches, and a failed one up to five
// times.
func eachBatch(ctx context.Context, texts []string, size int, do func([]string) error) error {
	for part := range slices.Chunk(texts, size) {
		var err error
		for try := range 5 {
			if try > 0 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(retryAfter << try):
				}
			}
			if err = do(part); err == nil || errors.As(err, new(errStop)) {
				break
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// retryAfter is half the first wait before a request is tried again; each
// wait is twice the one before.
var retryAfter = time.Second

// keep files the vectors under their texts.
func keep(to map[string][]float32, texts []string, vecs [][]float32, err error) error {
	if err != nil {
		return err
	}
	for i, t := range texts {
		if len(vecs[i]) != vectorLengths[0] || math.IsNaN(float64(vecs[i][0])) {
			return fmt.Errorf("a vector of %d values, want %d", len(vecs[i]), vectorLengths[0])
		}
		to[t] = vecs[i]
	}
	return nil
}

// waitHealthy waits until our own server answers.
func waitHealthy(ctx context.Context, url string, wait time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(url, "/")+"/health", nil)
		if err != nil {
			return err
		}
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return errors.New("our own server didn't start in time")
		case <-time.After(time.Second):
		}
	}
}
