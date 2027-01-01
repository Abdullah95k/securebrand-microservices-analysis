package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/embed"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/eval"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/linear"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/specialists"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// marksVectors has a plain classifier on vectors read a marked run's
// comments, as one more reader of "marks report". Every comment's vector is
// made anyway, so if this is good enough, a mood costs nothing more. It learns
// from the public comments that our small model learns from (deploy/classify),
// and is measured on the same ones left out.
type marksVectors struct {
	run, url, name, provider string
	wait, pause              time.Duration
	maxUSD, allUSD           float64
}

func marksVectorsCmd(args []string) error {
	c := marksVectors{pause: 2 * time.Second}
	fs := flag.NewFlagSet("marks vectors", flag.ExitOnError)
	fs.StringVar(&c.run, "run", "measure-1", "the marked set's name")
	fs.StringVar(&c.url, "url", "http://127.0.0.1:8080", "the server of our own model (deploy/classify), which has the public comments")
	fs.StringVar(&c.name, "name", "vectors", "what the report calls it, with the number of values behind it")
	fs.StringVar(&c.provider, "provider", "deepinfra", "where the vectors come from (analysis.providers)")
	fs.DurationVar(&c.wait, "wait", 0, "wait so long for the public comments")
	fs.Float64Var(&c.maxUSD, "max-usd", 0.10, "the run stops once it has cost this much")
	fs.Float64Var(&c.allUSD, "all-usd", 15, "what all trials together may cost")
	return withApp("marks vectors", args, fs, func(ctx context.Context, a *app.App) error { return c.ask(ctx, a.Pipeline, os.Stdout) })
}

// A publicSet is what the server hands out: comments that people marked.
type publicSet struct {
	Labels []string
	Learn  []publicComment
	Test   []publicComment // left out, and nothing in Learn is close to one
}

type publicComment struct {
	text  string
	label int
}

func (p *publicComment) UnmarshalJSON(b []byte) error {
	var pair []json.RawMessage
	if err := json.Unmarshal(b, &pair); err != nil {
		return err
	}
	if len(pair) != 2 {
		return fmt.Errorf("a comment and its label are two things, not %d", len(pair))
	}
	return errors.Join(json.Unmarshal(pair[0], &p.text), json.Unmarshal(pair[1], &p.label))
}

func (c marksVectors) ask(ctx context.Context, p *pipeline.Pipeline, w io.Writer) error {
	if c.run == "" || c.name == "" || c.maxUSD <= 0 {
		return errors.New("marks vectors: --run and --name are given, and --max-usd is above 0\n" + marksUsage)
	}
	pc, ok := p.Cfg.Providers[c.provider]
	if !ok || pc.Kind != "openai_compat" || pc.BaseURL == "" {
		return fmt.Errorf("provider %q isn't set up, or isn't an openai_compat one", c.provider)
	}
	v := p.Cfg.Vectors
	if !p.Pricing.Known(v.Model) {
		return fmt.Errorf("no price for %q in analysis.pricing", v.Model)
	}
	ids, ours, err := c.ours(ctx, p)
	if err != nil {
		return err
	}
	sets, err := c.sets(ctx)
	if err != nil {
		return err
	}
	// A comment in two sets is asked about once.
	place, public := map[string]int{}, []string{}
	bytes := 0
	for _, head := range slices.Sorted(maps.Keys(sets)) {
		for _, x := range slices.Concat(sets[head].Learn, sets[head].Test) {
			if _, ok := place[x.text]; !ok {
				place[x.text] = len(public)
				public = append(public, x.text)
				bytes += len(x.text)
			}
		}
	}
	for _, t := range ours {
		bytes += len(t)
	}
	usd := p.Pricing.Estimate(v.Model, 0, bytes, 0, 0, false).MissUSD
	spent, err := p.Store.TrialSpend(ctx)
	if err != nil {
		return err
	}
	if most := min(usd, c.maxUSD); spent+most > c.allUSD {
		return fmt.Errorf("about $%.3f, and all trials so far cost $%.2f: above --all-usd %.2f", most, spent, c.allUSD)
	}
	e := embed.OpenAI{BaseURL: pc.BaseURL, APIKey: pc.APIKey, Model: v.Model, Dims: v.Dims, Bytes: true, HTTP: &http.Client{Timeout: 2 * time.Minute}}
	t := &specialists.Trial{P: p, Run: c.run, Model: v.Model, MaxUSD: c.maxUSD, Pause: c.pause,
		Vectors: func(ctx context.Context, _ string, texts []string) ([][]float32, int, error) {
			return e.Embed(ctx, texts)
		}}
	o := &numbered{ew: ew{w: w}}
	o.line("vectors of %d public comments and %d of %s: expected cost about $%.3f, and it stops at $%.2f", len(public), len(ours), c.run, usd, c.maxUSD)
	publicVecs, err := t.Stored(ctx, 1, public)
	if err != nil {
		return err
	}
	ourVecs, err := t.Stored(ctx, 2, ours)
	if err != nil {
		return err
	}
	// As many values as ClickHouse keeps of a comment, and all.
	for _, dims := range slices.Compact([]int{v.CommentDims, v.Dims}) {
		began := time.Now()
		readings := make(map[string]any, len(ids))
		for _, id := range ids {
			readings[id] = map[string]any{}
		}
		for _, head := range slices.Sorted(maps.Keys(sets)) {
			set := sets[head]
			pick := func(from []publicComment) (x [][]float32, y []int) {
				for _, c := range from {
					x, y = append(x, specialists.Unit(publicVecs[place[c.text]], dims)), append(y, c.label)
				}
				return x, y
			}
			x, y := pick(set.Learn)
			m, hold, err := linear.LearnBest(x, y, len(set.Labels))
			if err != nil {
				return fmt.Errorf("%s: %w", head, err)
			}
			tx, ty := pick(set.Test)
			s := m.Test(tx, ty)
			each := make([]string, len(set.Labels))
			for k, l := range set.Labels {
				each[k] = fmt.Sprintf("%s: found %.1f, right %.1f", l, s.Found[k], s.Right[k])
			}
			o.line("%s-%d, %s: %.1f of 100 right of %d public comments left out (%s)", c.name, dims, head, s.Mean(), s.Texts, strings.Join(each, ", "))
			// Then from all.
			if m, err = linear.Learn(append(x, tx...), append(y, ty...), len(set.Labels), hold); err != nil {
				return fmt.Errorf("%s: %w", head, err)
			}
			for i, id := range ids {
				label, _ := m.Read(specialists.Unit(ourVecs[i], dims))
				var says any = set.Labels[label]
				if slices.Contains(eval.Heads[head], "yes") { // a yes or no is kept as one
					says = says == "yes"
				}
				readings[id].(map[string]any)[head] = says
			}
		}
		way := fmt.Sprintf("%s-%d", c.name, dims)
		if err := p.Store.SaveTrialRequest(ctx, c.run, store.TrialRequest{Way: way, Pass: 1, Request: 1, Model: v.Model, Outcome: store.TrialOK,
			Texts: len(ids), Answered: len(ids), LatencyMS: time.Since(began).Milliseconds()}, readings, false); err != nil {
			return err
		}
		o.line("%s: learnt and read %d comments of %s in %.0f s", way, len(ids), c.run, time.Since(began).Seconds())
	}
	o.line("cost of this run: $%.4f", t.Spent())
	return o.err
}

// ours are the marked run's comments, as their vectors are made.
func (c marksVectors) ours(ctx context.Context, p *pipeline.Pipeline) (ids, texts []string, err error) {
	places, err := p.Store.TrialTexts(ctx, c.run)
	if err != nil {
		return nil, nil, err
	}
	items, err := p.Store.TrialItems(ctx, places)
	if err != nil {
		return nil, nil, err
	}
	for _, x := range places {
		if it, ok := items[x.ContentID]; ok {
			if t := p.Outbound(it.Text, it.RemoveSpans, specialists.TextMost); t != "" {
				ids, texts = append(ids, x.ContentID), append(texts, t)
			}
		}
	}
	if len(ids) == 0 {
		return nil, nil, fmt.Errorf("marks vectors: no comments drawn for %q: \"marks sheet\" draws them", c.run)
	}
	return ids, texts, nil
}

// sets asks the server for the public comments, which it has before it has
// learnt from them.
func (c marksVectors) sets(ctx context.Context) (map[string]publicSet, error) {
	hc := &http.Client{Timeout: time.Minute}
	for end := time.Now().Add(c.wait); ; {
		sets, err := askSets(ctx, hc, strings.TrimRight(c.url, "/")+"/v1/sets")
		if err == nil {
			return sets, nil
		}
		if time.Now().After(end) {
			return nil, fmt.Errorf("marks vectors: no public comments from the server: %w", err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func askSets(ctx context.Context, hc *http.Client, url string) (map[string]publicSet, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	var sets map[string]publicSet
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&sets); err != nil {
		return nil, err
	}
	for head, s := range sets {
		values, known := eval.Heads[head]
		for _, l := range s.Labels {
			known = known && slices.Contains(values, l)
		}
		if !known || len(s.Learn) == 0 || len(s.Test) == 0 {
			return nil, fmt.Errorf("%q isn't a question with labels of ours, or has no comments", head)
		}
		for _, x := range slices.Concat(s.Learn, s.Test) {
			if x.label < 0 || x.label >= len(s.Labels) {
				return nil, fmt.Errorf("%s: a comment with label %d of %d", head, x.label, len(s.Labels))
			}
		}
	}
	if len(sets) == 0 {
		return nil, errors.New("no sets")
	}
	return sets, nil
}
