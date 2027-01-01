package main

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/fake"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/openaicompat"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/registry"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
)

// TestServerLoadPrints: a line for each number of requests at once, and no text.
// It needs no database, so nothing can be stored.
func TestServerLoadPrints(t *testing.T) {
	full, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	tax, err := taxonomy.Load("")
	if err != nil {
		t.Fatal(err)
	}
	reg, _ := registry.New(nil)
	reg.Add("textserver", fake.New("textserver"), false, 0)
	reg.Add("anthropic", fake.New("anthropic"), true, 0)
	c := serverLoad{levels: "2, 4", rounds: 2, need: 1000,
		load: pipeline.ServerLoad{P: pipeline.New(nil, reg, tax, full.Analysis, nil), Provider: "textserver", Model: "open-model", Comments: 5, Seed: 1}}
	var b strings.Builder
	if err := c.run(context.Background(), nil, &b); err != nil {
		t.Fatal(err)
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	for _, want := range []string{"open-model at textserver: made-up comments, 5 in a request", "at once requests failed tokens/s", " 2 4 0 ", " 4 8 0 ", " 0.0% ",
		"A request may take 10m0s (analysis.providers.textserver.timeout)."} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	for _, r := range b.String() {
		if r > 0x600 && r < 0x6ff {
			t.Fatalf("a comment is in:\n%s", b.String())
		}
	}
	for name, edit := range map[string]func(*serverLoad){
		"no number":          func(c *serverLoad) { c.levels = "4,many" },
		"no rounds":          func(c *serverLoad) { c.rounds = 0 },
		"no model":           func(c *serverLoad) { c.load.Model = "" },
		"somebody else's":    func(c *serverLoad) { c.load.Provider = "anthropic" },
		"too long a request": func(c *serverLoad) { c.load.Comments = 41 },
	} {
		bad := c
		edit(&bad)
		if err := bad.run(context.Background(), nil, &b); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// TestOwnServerPictures: a model on a server of our own is tried and loaded with
// our own pictures: told not to think, for nothing, and the load test asks about
// each picture once and keeps nothing.
func TestOwnServerPictures(t *testing.T) {
	var mu sync.Mutex
	asked := map[string]int{} // by the picture's post
	number := regexp.MustCompile(`رقم (\d+)`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string
			Messages []struct{ Content json.RawMessage }
			Effort   string `json:"reasoning_effort"`
			Most     int    `json:"max_completion_tokens"`
			Chat     struct {
				Think *bool `json:"enable_thinking"`
			} `json:"chat_template_kwargs"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if req.Effort != "" || req.Most == 0 || req.Chat.Think == nil || *req.Chat.Think {
			t.Errorf("asked with effort %q, at most %d tokens, thinking %v", req.Effort, req.Most, req.Chat.Think)
		}
		user := string(req.Messages[1].Content)
		if n := number.FindStringSubmatch(user); n == nil || !strings.Contains(user, "data:image/jpeg;base64,") {
			t.Errorf("asked %.300s", user)
		} else {
			mu.Lock()
			asked[n[1]]++
			mu.Unlock()
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{
			"content": `{"ocr":"خصم","desc":"x","people":2,"sent":"positive","conf":80,"topics":["other"],"flags":[]}`}}},
			"usage": map[string]any{"prompt_tokens": 1000, "completion_tokens": 50}})
	}))
	defer srv.Close()
	p, _, _ := trialPipeline(t, "http://elsewhere.invalid", "own/priced")
	pc := p.Cfg.Providers["textserver"]
	pc.BaseURL = srv.URL
	p.Cfg.Providers["textserver"] = pc
	p.Providers.Add("textserver", openaicompat.New(openaicompat.Config{BaseURL: srv.URL, VLLM: true}), false, 0)
	st, ctx := p.Store, context.Background()
	posts, jobs := trialPosts(8)
	if _, err := st.Ingest(ctx, posts, p.Plan); err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertMediaJobs(ctx, jobs, "analysis"); err != nil {
		t.Fatal(err)
	}
	var img bytes.Buffer
	if err := png.Encode(&img, image.NewRGBA(image.Rect(0, 0, 300, 200))); err != nil {
		t.Fatal(err)
	}
	files := pictureFiles{img.Bytes()}

	// The load: one picture first, then 1 and 2 at once, two rounds each.
	c := serverLoad{levels: "1, 2", rounds: 2, need: 1000, pictures: true, days: 3,
		load: pipeline.ServerLoad{P: p, Provider: "textserver", Model: "served-name", Comments: 20, Seed: 1}}
	var b strings.Builder
	if err := c.run(ctx, files, &b); err != nil {
		t.Fatal(err, b.String())
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	for _, want := range []string{"served-name at textserver: our own pictures, one a request", "pictures a day", " 1 2 0 ", " 2 4 0 ", "written about a picture"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	if len(asked) != 7 {
		t.Errorf("asked about %d pictures, want 7, each once: %v", len(asked), asked)
	}
	for _, n := range asked {
		if n != 1 {
			t.Errorf("a picture was asked about again: %v", asked)
		}
	}
	count := func(q string) (n int) {
		t.Helper()
		if err := st.DB.QueryRow(ctx, q).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(`SELECT (SELECT count(*) FROM analysis.model_trial_pictures) + (SELECT count(*) FROM analysis.model_trial_requests)
		+ (SELECT count(*) FROM analysis.provider_requests) + (SELECT count(*) FROM analysis.media_analyses)`); n != 0 {
		t.Errorf("%d rows kept, want none", n)
	}
	c.levels = "2, 4"
	if err := c.run(ctx, files, &b); err == nil || !strings.Contains(err.Error(), "8 pictures") || !strings.Contains(err.Error(), "13 are needed") {
		t.Errorf("too few pictures: %v", err)
	}

	// The trial: a model without a price is fine there, and one with a price
	// elsewhere costs nothing here.
	a := modelsAsk{run: "p1", models: "served-name,own/priced@none", provider: "textserver", pictures: 100, perPost: 20, days: 3, seed: 1, maxUSD: 15}
	if err := a.ask(ctx, p, files, &b); err != nil {
		t.Fatal(err, b.String())
	}
	if n := count(`SELECT count(*) FROM analysis.model_trial_requests WHERE outcome = 'ok' AND cost_usd = 0 AND way IN ('served-name', 'own/priced@none')`); n != 16 {
		t.Errorf("%d answers for nothing, want 16", n)
	}
	a.provider = "deepinfra"
	if err := a.ask(ctx, p, files, &b); err == nil || !strings.Contains(err.Error(), "no price") {
		t.Errorf("a model without a price, asked for money: %v", err)
	}
}
