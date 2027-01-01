package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/eval"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// marksClassify has a small model of our own read a marked run's comments
// (owner D-172), so "marks report" measures it against the person as it does
// every other model. The comments go to one server only, ours, which stands
// beside this command; nothing is paid.
type marksClassify struct {
	run, url, name string
	wait           time.Duration
}

// classifyAtOnce is how many comments go in one request.
const classifyAtOnce = 100

func (c marksClassify) ask(ctx context.Context, st *store.Store, w io.Writer) error {
	if c.name == "" || c.name == pipeline.TrialToday || c.name == store.TrialStored {
		return errors.New("marks classify: --name is the small model's own\n" + marksUsage)
	}
	texts, err := st.TrialTexts(ctx, c.run)
	if err != nil {
		return err
	}
	if len(texts) == 0 {
		return fmt.Errorf("marks classify: no comments drawn for %q: \"marks sheet\" draws them", c.run)
	}
	items, err := st.TrialItems(ctx, texts)
	if err != nil {
		return err
	}
	texts = slices.DeleteFunc(texts, func(x store.TrialText) bool { _, ok := items[x.ContentID]; return !ok })
	if err := c.ready(ctx); err != nil {
		return err
	}
	server := eval.Classifier{URL: c.url, HTTP: &http.Client{Timeout: 5 * time.Minute}}
	moods, says, began := map[string]int{}, []string{}, time.Now()
	request := 0
	for part := range slices.Chunk(texts, classifyAtOnce) {
		request++
		in := make([]string, len(part))
		for i, x := range part {
			in[i] = items[x.ContentID].Text
		}
		start := time.Now()
		res, heads, err := server.Classify(ctx, in)
		if err != nil {
			return err
		}
		if !slices.Contains(heads, "sentiment") {
			return errors.New("marks classify: the server gives no mood")
		}
		says = heads
		readings := make(map[string]any, len(part))
		for i, x := range part {
			readings[x.ContentID] = onlyHeads(res[i], heads)
			moods[res[i].Sentiment]++
		}
		if err := st.SaveTrialRequest(ctx, c.run, store.TrialRequest{Way: c.name, Pass: 1, Request: request, Model: c.name, Outcome: store.TrialOK,
			Texts: len(part), Answered: len(part), LatencyMS: time.Since(start).Milliseconds()}, readings, false); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintf(w, "%s read %d comments of %s in %.1f s (%s); it says: %s. No cost, nothing sent outside.\n", c.name, len(texts), c.run,
		time.Since(began).Seconds(), counted(moods), strings.Join(says, ", "))
	return err
}

// onlyHeads is a reading with the labels the server gives and no others, so
// the report doesn't count as "no" what it was never asked.
func onlyHeads(r core.Result, heads []string) map[string]any {
	all := map[string]any{"sentiment": r.Sentiment, "intent": r.Intent, "emotion": r.Emotion, "toxicity": r.Toxicity, "lang": r.Lang, "dialect": r.Dialect,
		"sarcasm": r.Sarcasm, "spam": r.Spam, "urgent": r.Urgent}
	maps.DeleteFunc(all, func(h string, _ any) bool { return !slices.Contains(heads, h) })
	all["confidence"] = r.Confidence
	return all
}

// ready waits for the server, which learns before it answers.
func (c marksClassify) ready(ctx context.Context) error {
	if c.wait <= 0 {
		return nil
	}
	ctx, stop := context.WithTimeout(ctx, c.wait)
	defer stop()
	hc := &http.Client{Timeout: 10 * time.Second}
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.url, "/")+"/healthz", nil)
		if err != nil {
			return err
		}
		if resp, err := hc.Do(req); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("marks classify: the server isn't ready after %s", c.wait)
		case <-time.After(2 * time.Second):
		}
	}
}
