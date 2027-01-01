package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// teacherModels stands in for the open models: each finds electricity where
// the text or its post has it. "own/plain" can't follow a schema, "own/eager"
// says "services" everywhere, too, and "own/mute" leaves the last item out.
type teacherModels struct {
	t     *testing.T
	power string
	mu    sync.Mutex
	asked []string // the models, in the order they were asked
	items map[string]int
}

func (f *teacherModels) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Model    string
		Messages []struct {
			Role    string
			Content json.RawMessage
		}
		ResponseFormat struct {
			Type       string
			JSONSchema json.RawMessage `json:"json_schema"`
		} `json:"response_format"`
		ReasoningEffort string `json:"reasoning_effort"`
		MaxTokens       int    `json:"max_tokens"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || r.Header.Get("Authorization") != "Bearer secret" || in.ReasoningEffort != "none" || len(in.Messages) != 2 {
		f.t.Errorf("%s: %v, %q", r.URL.Path, err, in.ReasoningEffort)
	}
	schema := in.ResponseFormat.Type == "json_schema"
	if schema != strings.Contains(string(in.ResponseFormat.JSONSchema), f.power) {
		f.t.Errorf("the schema lists the topics: %s", in.ResponseFormat.JSONSchema)
	}
	if in.Model == "own/plain" && schema {
		http.Error(w, `{"error":{"message":"no schemas here"}}`, http.StatusBadRequest)
		return
	}
	var parts []struct{ Text string }
	if err := json.Unmarshal(in.Messages[1].Content, &parts); err != nil || len(parts) != 1 {
		f.t.Errorf("%v: %s", err, in.Messages[1].Content)
		return
	}
	var items []prompt.TopicsItem
	if err := json.Unmarshal([]byte(strings.TrimSuffix(strings.TrimPrefix(parts[0].Text, "<items>\n"), "\n</items>")), &items); err != nil {
		f.t.Errorf("%v: %s", err, parts[0].Text)
	}
	if in.MaxTokens != 2000+150*len(items) {
		f.t.Errorf("%d tokens for %d items", in.MaxTokens, len(items))
	}
	var out []map[string]any
	for i, it := range items {
		if it.I != i+1 || it.Page != "أخبار" || (it.Kind == core.KindPost) != (it.Post == "") || it.Kind != items[0].Kind {
			f.t.Errorf("item %d: %+v", i, it)
		}
		topics := []string{"other"}
		if strings.Contains(it.Text+it.Post, "كهرباء") {
			topics = []string{f.power}
		}
		switch {
		case in.Model == "own/eager":
			topics = append(topics, "services", "no.such.topic")
		case in.Model == "own/mute" && i == len(items)-1:
			continue
		}
		out = append(out, map[string]any{"i": it.I, "topics": topics})
	}
	answer, _ := json.Marshal(map[string]any{"items": out})
	f.mu.Lock()
	f.asked = append(f.asked, in.Model)
	f.items[in.Model] += len(items)
	f.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"content": string(answer)}}},
		"usage": map[string]any{"prompt_tokens": 1000, "completion_tokens": 100, "prompt_tokens_details": map[string]any{"cached_tokens": 400}}})
}

// TestTeachers: each model is asked for the topics alone, and held against
// both of today's readings, alone and with every other one.
func TestTeachers(t *testing.T) {
	models := &teacherModels{t: t, items: map[string]int{}}
	srv := httptest.NewServer(models)
	defer srv.Close()
	p, _, tax := trialPipeline(t, srv.URL, "own/plain", "own/eager", "own/mute")
	p.Cfg.Pricing["own/dear"] = config.ModelPrice{Input: 100, Output: 100, CacheRead: 100}
	st, ctx := p.Store, context.Background()
	power := topicAbout(t, tax.IDs(), "electric")
	models.power = power
	if !tax.Valid("services") {
		t.Fatal("the list has no topic services")
	}
	at := time.Now().Add(-3 * time.Hour)
	var items []*core.Item
	var places []store.TrialText
	readings := [2]map[string]any{{}, {}}
	add := func(id, post, text string, first, second []string) {
		it := &core.Item{ContentID: id, Kind: core.KindPost, ThreadID: id, Platform: "facebook", SourceID: "fb:page:1", SourceName: "أخبار", AuthorKey: []byte{byte(len(items))},
			Text: text, Status: core.StatusVisible, Version: 1, CreatedAt: at, ObservedAt: at}
		route := core.RoutePost
		if post != "" {
			it.Kind, it.ThreadID, it.ParentID, route = core.KindComment, post, post, core.RouteComment
		}
		items = append(items, it)
		places = append(places, store.TrialText{ContentID: id, CreatedAt: at, Place: len(items), Route: route, Request: len(items)/5 + 1})
		readings[0][id], readings[1][id] = core.Result{Topics: first}, core.Result{Topics: second}
	}
	// 25 posts about electricity: today's second reading says so, too, but for
	// five. 10 comments under the first, and one under another post.
	for i := range 25 {
		second := []string{power}
		if i < 5 {
			second = []string{"services"}
		}
		add(fmt.Sprintf("fb:post:%d", i), "", fmt.Sprintf("انقطاع الكهرباء %d", i), []string{power}, second)
	}
	add("fb:post:99", "", "مبروك", []string{"other"}, nil)
	for i := range 10 {
		add(fmt.Sprintf("fb:comment:%d", i), "fb:post:1", fmt.Sprintf("صحيح %d", i), []string{power, "services"}, []string{power})
	}
	add("fb:comment:99", "fb:post:99", "شكراً", []string{"other"}, []string{"other"})
	if _, err := st.Ingest(ctx, items, p.Plan); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveTrialTexts(ctx, "full", places); err != nil {
		t.Fatal(err)
	}
	for i, r := range readings {
		if err := st.SaveTrialRequest(ctx, "full", store.TrialRequest{Way: pipeline.TrialToday, Pass: i + 1, Request: 1, Model: "fake", Outcome: store.TrialOK, CostUSD: 0.5}, r, false); err != nil {
			t.Fatal(err)
		}
	}

	c := specialistsAsk{run: "full", provider: "deepinfra", teachers: "own/plain@none, own/eager@none,own/mute@none", maxUSD: 3, allUSD: 15}
	var b strings.Builder
	if err := c.measure(ctx, p, &b); err != nil {
		t.Fatal(err, b.String())
	}
	out := b.String()
	for _, want := range []string{
		`001  run full: 3 models name the topics of 37 texts; expected cost at most about \$0\.\d\d, and it stops at \$3\.00; all trials so far \$1\.00 of \$15\.00`,
		`asked \| own/eager@none \| 3 requests \(ok 3\) \| 37 texts, no answer for 0 \| topics not on the list: 37 \| tokens: 1800 in, 1200 more from the server's cache, 300 out, 0 of these thinking \| \d\.\d s a request \| \$0\.003, \$0\.089 per 1,000 texts`,
		`asked \| own/mute@none \| 3 requests \(ok 3\) \| 37 texts, no answer for 3 \|`,
		`asked \| own/plain@none \| 3 requests \(rejected 3\) \| 37 texts, no answer for 37`,
		`asked \| own/plain@none \| why the last failed: .*no schemas here`,
		`asked \| own/plain@none \(free\) \| 3 requests \(ok 3\) \| 37 texts, no answer for 0`,
		`topics \| posts \| today's model again \| 26 texts \| beside the first reading: one in common 80\.8 ± \d+\.\d, all the same 80\.8 `,
		`topics \| posts \| own/plain@none \| 26 texts, none answered`,
		`topics \| posts \| own/plain@none \(free\) \| 26 of 26 texts answered \| beside today's first reading: one in common 100\.0 ± 0\.0, all the same 100\.0 ± 0\.0, an area in common 100\.0 ± 0\.0 \| beside the second: one in common 80\.8 .* \| 0\.96 topics a text, none for 1 texts \| of these topics 100\.0% are in one of today's readings or both, 80\.0% in both \| of the 20 topics both of today's readings gave, 100\.0%`,
		`topics \| posts \| own/eager@none \| 26 of 26 .* all the same 0\.0 .* \| 1\.96 topics a text, none for 0 texts \| of these topics 58\.8% are in one of today's readings or both, 39\.2% in both \| of the 20`,
		`topics \| comments \| own/eager@none \| 11 of 11 texts answered \| .* \| of these topics 95\.2% are in one of today's readings or both, 47\.6% in both \| of the 10 topics both of today's readings gave, 100\.0%`,
		`topics \| comments \| own/mute@none \| 10 of 11 texts answered`,
		`both say \| posts \| own/eager@none \+ own/plain@none \(free\) \| 26 texts, the same topics in 0\.0% \| a topic both gave in 96\.2% of the texts, 0\.96 topics a text \| of these topics 100\.0% are in one of today's readings or both, 80\.0% in both \| of the 20 topics both of today's readings gave, 100\.0% \| both gave none for 0 texts, and one of today's readings or both none for 0 of them`,
		`both say \| comments \| own/mute@none \+ own/plain@none \(free\) \| 10 texts, the same topics in 100\.0%`,
		`cost of these models on this run's texts: \$0\.010`,
	} {
		if !regexp.MustCompile(want).MatchString(out) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	if regexp.MustCompile(`\p{Arabic}`).MatchString(out) {
		t.Errorf("a text in:\n%s", out)
	}
	for i, l := range strings.Split(strings.TrimSpace(out), "\n") {
		if !strings.HasPrefix(l, fmt.Sprintf("%03d  ", i+1)) {
			t.Errorf("line %d: %s", i+1, l)
		}
	}
	// The run's own readings are as they were.
	if rs, err := st.TrialReadings(ctx, "full"); err != nil || len(rs) != 2*len(items) {
		t.Errorf("%d readings, %v", len(rs), err)
	}

	// Again: what was answered isn't asked again. One more model that costs
	// more than what is left reads what the money reaches for, and comes last.
	before := len(models.asked)
	c.teachers, c.maxUSD = "own/dear@none,"+c.teachers, 1.5
	b.Reset()
	if err := c.measure(ctx, p, &b); err != nil {
		t.Fatal(err, b.String())
	}
	more := models.asked[before:]
	if len(more) == 0 || len(more) >= 3 || slices.ContainsFunc(more, func(m string) bool { return m != "own/dear" }) ||
		!strings.Contains(b.String(), "002  the money for this run is used up: the dearest models read only some of the texts, or none") ||
		!strings.Contains(b.String(), fmt.Sprintf("asked | own/dear@none | %d requests (ok %d)", len(more), len(more))) {
		t.Errorf("asked %v:\n%s", more, b.String())
	}

	// Nothing is asked against the limits, or without a price.
	before = len(models.asked)
	for what, edit := range map[string]func(*specialistsAsk){
		"no money":          func(c *specialistsAsk) { c.maxUSD = 0 },
		"above all trials'": func(c *specialistsAsk) { c.allUSD = 1 },
		"no such run":       func(c *specialistsAsk) { c.run = "none" },
		"no price":          func(c *specialistsAsk) { c.teachers = "own/free" },
		"twice":             func(c *specialistsAsk) { c.teachers = "own/eager,own/eager" },
		"only some texts":   func(c *specialistsAsk) { c.teachers = "own/eager:100" },
		"no provider":       func(c *specialistsAsk) { c.provider = "anthropic" },
	} {
		bad := c
		edit(&bad)
		if err := bad.measure(ctx, p, &b); err == nil {
			t.Errorf("%s: no error", what)
		}
	}
	if got := len(models.asked); got != before {
		t.Errorf("%d requests were sent all the same", got-before)
	}
}
