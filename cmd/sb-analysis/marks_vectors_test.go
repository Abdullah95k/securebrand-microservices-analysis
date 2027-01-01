package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// TestMarksVectors: a plain classifier learns from the public comments of the
// small model's server, is measured on those left out, and reads the marked
// run as two more readers. Counts only, and its cost counts with the trials'.
func TestMarksVectors(t *testing.T) {
	srvOf := &fitModels{t: t, asks: map[string]int{}}
	srv := httptest.NewServer(srvOf)
	defer srv.Close()
	p, _, _ := trialPipeline(t, srv.URL+"/v1/openai")
	st, ctx := p.Store, context.Background()

	// The stand-in's vectors tell apart electricity, internet and the rest.
	says := []string{"الكهرباء زينة", "internet سيئ", "شلونكم"}
	moods := func(from, to int) (out [][]any) {
		for i := from; i < to; i++ {
			out = append(out, []any{fmt.Sprintf("%s %d", says[i%3], i), i % 3})
		}
		return out
	}
	insults := [][]any{}
	for i := range 60 { // each is in the other set too, and is asked about once
		insults = append(insults, []any{fmt.Sprintf("%s %d", says[i%3], i+60), min(1, i%3)})
	}
	sets := map[string]any{
		"sentiment": map[string]any{"labels": []string{"positive", "negative", "neutral"}, "learn": moods(0, 90), "test": moods(90, 120)},
		"toxicity":  map[string]any{"labels": []string{"none", "mild"}, "learn": insults[:45], "test": insults[45:]},
		"hate":      map[string]any{"labels": []string{"no", "yes"}, "learn": insults[:45], "test": insults[45:]},
	}
	looks := 0
	own := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if looks++; looks == 1 || r.URL.Path != "/v1/sets" {
			http.Error(w, `{"error":"not yet"}`, http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(sets)
	}))
	defer own.Close()

	at := time.Now().Add(-3 * time.Hour)
	var items []*core.Item
	var places []store.TrialText
	for i := range 9 {
		id := fmt.Sprintf("fb:comment:%d", i)
		items = append(items, &core.Item{ContentID: id, Platform: "facebook", Kind: core.KindComment, SourceID: "fb:page:1", ThreadID: "fb:post:1", ParentID: "fb:post:1",
			AuthorKey: []byte{byte(i)}, Status: core.StatusVisible, Version: 1, CreatedAt: at, ObservedAt: at, Text: fmt.Sprintf("%s هسه %d", says[i%3], i)})
		places = append(places, store.TrialText{ContentID: id, CreatedAt: at, Place: i + 1, Route: core.RouteComment, Request: 1})
	}
	if _, err := st.Ingest(ctx, items, p.Plan); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveTrialTexts(ctx, "measure-1", places); err != nil {
		t.Fatal(err)
	}

	c := marksVectors{run: "measure-1", url: own.URL, name: "vectors", provider: "deepinfra", wait: time.Minute, pause: time.Millisecond, maxUSD: 0.1, allUSD: 15}
	var b strings.Builder
	if err := c.ask(ctx, p, &b); err != nil {
		t.Fatal(err, b.String())
	}
	for _, want := range []string{
		`001  vectors of 120 public comments and 9 of measure-1: expected cost about \$0\.000, and it stops at \$0\.10`,
		`vectors-512, sentiment: 100\.0 of 100 right of 30 public comments left out \(positive: found 100\.0, right 100\.0, negative: found 100\.0, right 100\.0, neutral: `,
		`vectors-512, toxicity: 100\.0 of 100 right of 15 public comments left out \(none: `,
		`vectors-512: learnt and read 9 comments of measure-1 in \d+ s`,
		`vectors-512, hate: 100\.0 of 100 right of 15 public comments left out \(no: `,
		`vectors-1024, sentiment: 100\.0 of 100`,
		`cost of this run: \$0\.0000`,
	} {
		if !regexp.MustCompile(want).MatchString(b.String()) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	if regexp.MustCompile(`\p{Arabic}`).MatchString(b.String()) {
		t.Errorf("a text in:\n%s", b.String())
	}
	readings, err := st.TrialReadings(ctx, "measure-1")
	if err != nil {
		t.Fatal(err)
	}
	ways := map[string]int{}
	for _, r := range readings {
		ways[r.Way]++
		i := int(r.ContentID[len(r.ContentID)-1] - '0')
		if want := []string{"positive", "negative", "neutral"}[i%3]; r.Result.Sentiment != want {
			t.Errorf("%s, comment %d: %q, want %q", r.Way, i, r.Result.Sentiment, want)
		}
		if want := []string{"none", "mild", "mild"}[i%3]; r.Result.Toxicity != want || r.Result.Hate != (want == "mild") || r.Result.Intent != "" {
			t.Errorf("%s, comment %d: %q and %v, want %q", r.Way, i, r.Result.Toxicity, r.Result.Hate, want)
		}
	}
	if len(ways) != 2 || ways["vectors-512"] != 9 || ways["vectors-1024"] != 9 {
		t.Errorf("readings: %v", ways)
	}
	var usd float64
	if err := st.DB.QueryRow(ctx, `SELECT sum(cost_usd) FROM analysis.model_trial_requests WHERE run = 'specialists:measure-1'`).Scan(&usd); err != nil || usd <= 0 {
		t.Errorf("cost kept: %v, %v", usd, err)
	}

	// Refused before anything is asked.
	asked := srvOf.asks["/v1/openai/embeddings"]
	for what, edit := range map[string]func(*marksVectors){
		"no money":          func(c *marksVectors) { c.maxUSD = 0 },
		"above all trials'": func(c *marksVectors) { c.allUSD = 0 },
		"no such run":       func(c *marksVectors) { c.run = "none" },
		"no provider":       func(c *marksVectors) { c.provider = "anthropic" },
		"no server":         func(c *marksVectors) { c.url, c.wait = own.URL+"/none", 0 },
		"a label unknown": func(*marksVectors) {
			sets["sentiment"] = map[string]any{"labels": []string{"glad"}, "learn": moods(0, 3), "test": moods(3, 6)}
		},
	} {
		bad := c
		edit(&bad)
		if err := bad.ask(ctx, p, &b); err == nil {
			t.Errorf("%s: no error", what)
		}
		sets["sentiment"] = map[string]any{"labels": []string{"positive", "negative", "neutral"}, "learn": moods(0, 90), "test": moods(90, 120)}
	}
	if got := srvOf.asks["/v1/openai/embeddings"]; got != asked {
		t.Errorf("%d requests were sent all the same", got-asked)
	}
}
