package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/fake"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/registry"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
)

// openModels stands in for the server of the open models. "own/good" reads
// like today's model, but calls every text negative; "own/loose" gives JSON
// only when no schema is enforced; "own/strict-no" is refused the schema and
// repeats what it was sent; "own/down" has no server.
type openModels struct {
	t    *testing.T
	mu   sync.Mutex
	seen map[string][]map[string]any
}

func (o *openModels) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	var req map[string]any
	if err := json.Unmarshal(b, &req); err != nil || r.Header.Get("Authorization") != "Bearer secret" {
		o.t.Errorf("request %s: %v", b, err)
	}
	model := req["model"].(string)
	o.mu.Lock()
	o.seen[model] = append(o.seen[model], req)
	o.mu.Unlock()
	msgs := req["messages"].([]any)
	system := msgs[0].(map[string]any)["content"].(string)
	user := msgs[1].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	enforced := req["response_format"].(map[string]any)["type"] == "json_schema"
	resp, _ := fake.New("x").Complete(r.Context(), provider.Request{System: system, User: user})
	text := regexp.MustCompile(`"sent":"\w+"`).ReplaceAllString(resp.Text, `"sent":"negative"`)
	switch {
	case model == "own/down":
		http.Error(w, "no", 404)
		return
	case model == "own/strict-no" && enforced:
		w.WriteHeader(422)
		_, _ = fmt.Fprintf(w, `{"detail":[{"msg":"schema not supported, الكهرباء","input":%q}]}`, user)
		return
	case model == "own/loose" && enforced:
		text = "I think that"
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"model": model,
		"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"content": text, "reasoning_content": "Well, let me think"}}},
		"usage":   map[string]any{"prompt_tokens": 1000, "completion_tokens": 100, "prompt_tokens_details": map[string]any{"cached_tokens": 400}, "estimated_cost": 0.01}})
}

func TestModels(t *testing.T) {
	db := testenv.Postgres(t)
	ctx := context.Background()
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	full, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg := full.Analysis
	for name, r := range cfg.Routes {
		r.Provider, r.FallbackProvider, r.Model = "primary", "", "fake"
		cfg.Routes[name] = r
	}
	models := &openModels{t: t, seen: map[string][]map[string]any{}}
	srv := httptest.NewServer(models)
	defer srv.Close()
	pc := cfg.Providers["deepinfra"]
	pc.BaseURL, pc.APIKey = srv.URL, "secret"
	cfg.Providers["deepinfra"] = pc
	for _, m := range []string{"fake", "own/good", "own/loose", "own/strict-no", "own/down"} {
		cfg.Pricing[m] = config.ModelPrice{Input: 1, Output: 1, CacheRead: 1}
	}
	tax, err := taxonomy.Load("")
	if err != nil {
		t.Fatal(err)
	}
	st := store.New(db, time.UTC)
	if _, err := st.SeedTopicsIfEmpty(ctx, tax); err != nil {
		t.Fatal(err)
	}
	reg, _ := registry.New(nil)
	today := fake.New("primary")
	reg.Add("primary", today, true, 0)
	p := pipeline.New(st, reg, tax, cfg, nil)
	at := time.Now().Add(-3 * time.Hour)
	var items []*core.Item
	for i := range 24 {
		platform, code := "facebook", "fb"
		if i%2 == 1 {
			platform, code = "tiktok", "tt"
		}
		post := fmt.Sprintf("%s:post:%d", code, 100000000000000+i%8)
		it := &core.Item{ContentID: fmt.Sprintf("%s:comment:%d", code, i), Platform: platform, Kind: core.KindComment, SourceID: code + ":page:1", ThreadID: post,
			ParentID: post, AuthorKey: []byte{byte(i)}, CreatedAt: at, ObservedAt: at, Text: fmt.Sprintf("شكرا رجعت الكهرباء %d <script>alert(1)</script>", i), Status: core.StatusVisible, Version: 1}
		if i >= 16 { // the posts
			it.Kind, it.ContentID, it.ParentID, it.SourceName = core.KindPost, post, "", "أخبار بغداد"
			it.Text = strings.Repeat("خبر طويل عن الكهرباء في بغداد. ", 40)
		}
		items = append(items, it)
	}
	if _, err := st.Ingest(ctx, items, p.Plan); err != nil {
		t.Fatal(err)
	}
	for _, step := range []func(context.Context) error{p.SubmitBatches, p.PollBatches} {
		if err := step(ctx); err != nil {
			t.Fatal(err)
		}
	}
	count := func(q string) (n int) {
		t.Helper()
		if err := db.QueryRow(ctx, q).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := count(`SELECT count(*) FROM analysis.analyses`)
	booked := count(`SELECT count(*) FROM analysis.provider_requests`)
	asked := today.Calls()

	c := modelsAsk{run: "t1", models: "own/good@none, own/loose@nothink,own/strict-no,own/down,own/good@low:4", provider: "deepinfra",
		comments: 48, posts: 32, perPost: 20, days: 3, seed: 1, maxUSD: 15, temperature: 0.2}
	var b strings.Builder
	if err := c.ask(ctx, p, &b); err != nil {
		t.Fatal(err, b.String())
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	groups := count(`SELECT count(DISTINCT request) FROM analysis.model_trial_texts WHERE run = 't1'`)
	for _, want := range []string{
		"run t1: 24 texts in " + fmt.Sprint(groups) + " requests (comment 16, facebook 12, post 8, tiktok 12)",
		fmt.Sprintf("[1] today's, fake %d %d 0 0 0 0 0 24 24 0", groups, groups),
		fmt.Sprintf("[2] today's again %d %d", groups, groups),
		"own/down 3 0 0 0 0 0 3",
		fmt.Sprintf("own/good@none %d %d 0 0 0 0 0 24 24 0", groups, groups),
		"own/loose@nothink 3 0 3 0 0 0 0", fmt.Sprintf("own/loose@nothink (free) %d %d", groups, groups),
		"own/strict-no 3 0 0 0 0 3 0", fmt.Sprintf("own/strict-no (free) %d %d", groups, groups),
		`failed at last with: provider: status 422`,
		// DeepInfra's own figure for the cost; thinking it shows but doesn't count.
		fmt.Sprintf("%d %d %d %d 0.0 0.0 $%.3f $", 600*groups, 400*groups, 100*groups, 4*groups, 0.01*float64(groups)),
		"mood 100.0 ± 0.0 0.0 ± 0.0", "intent 100.0 ± 0.0 100.0 ± 0.0", "spam 0: 0, +0",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	for _, no := range []string{"الكهرباء", "شكرا", "بغداد", ":comment:", ":post:", "secret"} {
		if strings.Contains(b.String(), no) {
			t.Errorf("%q is in:\n%s", no, b.String())
		}
	}
	// How each was asked.
	good := models.seen["own/good"][0]
	if good["max_tokens"] != float64(16000) || good["max_completion_tokens"] != nil || good["temperature"] != 0.2 || good["chat_template_kwargs"] != nil {
		t.Errorf("asked with %v, %v, %v", good["max_tokens"], good["temperature"], good["chat_template_kwargs"])
	}
	efforts := map[any]int{}
	for _, r := range models.seen["own/good"] {
		efforts[r["reasoning_effort"]]++
	}
	if efforts["none"] != groups || efforts["low"] == 0 || efforts["low"] >= groups {
		t.Errorf("efforts %v of %d requests", efforts, groups)
	}
	last := models.seen["own/loose"][len(models.seen["own/loose"])-1]
	if fmt.Sprint(last["chat_template_kwargs"]) != "map[enable_thinking:false]" || fmt.Sprint(last["response_format"]) != "map[type:json_object]" ||
		!strings.Contains(fmt.Sprint(last["messages"]), "follows this JSON schema") {
		t.Errorf("without a schema: %v %v", last["chat_template_kwargs"], last["response_format"])
	}
	// Nothing of it reaches what we store, count or publish.
	if n := count(`SELECT count(*) FROM analysis.analyses`); n != before {
		t.Errorf("%d readings, %d before", n, before)
	}
	if n := count(`SELECT count(*) FROM analysis.provider_requests`); n != booked {
		t.Errorf("%d requests in the day's spend, %d before", n, booked)
	}

	// The same run goes on: only what has no answer is asked again.
	calls, server := today.Calls(), len(models.seen["own/good"])
	if calls != asked+2*groups {
		t.Errorf("today's model was asked %d times for %d requests", calls-asked, groups)
	}
	if err := c.ask(ctx, p, io.Discard); err != nil {
		t.Fatal(err)
	}
	if today.Calls() != calls || len(models.seen["own/good"]) != server || len(models.seen["own/down"]) != 6 {
		t.Errorf("asked again: today's %d, good %d, down %d", today.Calls()-calls, len(models.seen["own/good"])-server, len(models.seen["own/down"]))
	}
	// The money is one amount for all runs.
	spent, err := st.TrialSpend(ctx)
	if err != nil || spent < 0.01*float64(3*groups) {
		t.Errorf("spent %v (%v)", spent, err)
	}
	c.run, c.maxUSD = "t2", spent
	if err := c.ask(ctx, p, io.Discard); err == nil || !strings.Contains(err.Error(), "above --max-usd") {
		t.Errorf("above the limit: %v", err)
	}
	stop := &pipeline.ModelTrial{P: p, Run: "t2", MaxUSD: spent}
	plan, err := stop.Plan(ctx, pipeline.TrialSample{})
	if err != nil {
		t.Fatal(err)
	}
	if err := stop.Ask(ctx, []pipeline.ModelWay{{Model: pipeline.TrialToday}}, plan); err == nil || !strings.Contains(err.Error(), "used up") {
		t.Errorf("the money is used up: %v", err)
	}

	// The reader's page.
	pairs, err := modelPairsOf(ctx, st, "t1", []string{"own/good@none", "own/strict-no (free)"}, 10)
	if err != nil || len(pairs.pairs) != 10 {
		t.Fatal(err, len(pairs.pairs))
	}
	b.Reset()
	if n, err := pairs.sheet(ctx, &b, st, tax); err != nil || n != 10 {
		t.Fatal(n, err)
	}
	page := regexp.MustCompile(`sha256-[^"]+`).ReplaceAllString(b.String(), "") // any letters may stand in it
	for _, no := range []string{"own/", "good", "strict", "today", "fake", "<script>alert", "otherFirst", ":comment:", "url("} {
		if strings.Contains(page, no) {
			t.Errorf("the page holds %q", no)
		}
	}
	for _, want := range []string{"&lt;script&gt;alert(1)", "سلبي", "إيجابي", "كهرباء", `data-code="` + pairs.code + `"`} {
		if !strings.Contains(page, want) {
			t.Errorf("the page has no %q", want)
		}
	}
	if path := os.Getenv("MODELS_SHEET"); path != "" { // to look at the page
		_ = os.WriteFile(path, []byte(b.String()), 0o600)
	}
	// The line it makes, all for the other models.
	line := pairs.code
	firsts := 0
	for _, x := range pairs.pairs {
		m := "B"
		if x.otherFirst {
			m = "A"
			firsts++
		}
		line += fmt.Sprint(" ", x.text.Place, m)
	}
	if firsts == 0 || firsts == 10 {
		t.Errorf("the other model came first %d times of 10", firsts)
	}
	b.Reset()
	if err := pairs.score(&b, line); err != nil {
		t.Fatal(err)
	}
	if got := regexp.MustCompile(`(\d+) better, 0 today's better, 0 as good`).FindAllString(b.String(), -1); len(got) != 2 {
		t.Errorf("score:\n%s", b.String())
	}
	if err := pairs.score(io.Discard, "m000000 1A"); err == nil {
		t.Error("another page's line was taken")
	}

	// An erased text leaves the test too, and the others keep their numbers.
	first := pairs.pairs[0].text
	if _, err := db.Exec(ctx, `DELETE FROM analysis.model_trial_texts WHERE content_id = $1`, first.ContentID); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT count(*) FROM analysis.model_trial_readings WHERE content_id = '` + first.ContentID + `'`); n != 0 {
		t.Errorf("%d readings of an erased text", n)
	}
	again, err := modelPairsOf(ctx, st, "t1", []string{"own/good@none", "own/strict-no (free)"}, 10)
	if err != nil || again.code != pairs.code || again.pairs[0].text != pairs.pairs[1].text || again.pairs[0].otherFirst != pairs.pairs[1].otherFirst {
		t.Errorf("after an erasure: %v", err)
	}
}

// The page has a word for everything a reading can say.
func TestModelsSheetWords(t *testing.T) {
	for _, s := range prompt.Sentiments {
		if moodsAR[s] == "" {
			t.Errorf("no word for the mood %q", s)
		}
	}
	for _, s := range prompt.Intents {
		if intentsAR[s] == "" {
			t.Errorf("no word for the intent %q", s)
		}
	}
	if len(intentsAR) != len(prompt.Intents) {
		t.Error("words for intents that aren't there")
	}
}

func TestParseModelWay(t *testing.T) {
	for in, want := range map[string]string{
		"a/B-1.5": "a/B-1.5 0", " a/B@none:300 ": "a/B@none 300", "a/B@nothink": "a/B@nothink 0",
		"": "", "today": "", "a/B:x": "", "a/B:0": "",
	} {
		w, err := pipeline.ParseModelWay(in)
		if got := fmt.Sprint(w.Name(), " ", w.Texts); (err != nil) != (want == "") || err == nil && got != want {
			t.Errorf("%q: %q, %v", in, got, err)
		}
	}
	if w, _ := pipeline.ParseModelWay("a@nothink"); !w.NoThink || w.Effort != "" {
		t.Errorf("%+v", w)
	}
}
