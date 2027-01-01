package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// readyModels stands in for the server of ready-made classifiers
// (deploy/topics/server.py). Each finds electricity where the text has it.
type readyModels struct {
	t      *testing.T
	mu     sync.Mutex
	labels map[string]map[string]int // model: a label about electricity, at most so many at once: readings
}

func (f *readyModels) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" {
		_ = json.NewEncoder(w).Encode(map[string]any{"models": map[string]any{
			"all":    map[string]any{"kind": "together", "answers": []string{}},
			"broken": map[string]any{"kind": "pairs", "answers": []string{}},
			"one":    map[string]any{"kind": "pairs", "answers": []string{}},
			"web":    map[string]any{"kind": "fixed", "answers": []string{"format_spam_ads", "topic_industrial", "topic_social_life"}},
		}})
		return
	}
	var in struct {
		Model  string
		Texts  []string
		Labels [][]string
		AtOnce int `json:"at_once"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || r.URL.Path != "/v1/fit" {
		f.t.Errorf("%s: %v", r.URL.Path, err)
	}
	power := func(s string) bool { return strings.Contains(s, "كهرباء") || strings.Contains(s, "lectric") }
	scores := make([][]float64, len(in.Texts))
	for i, text := range in.Texts {
		switch in.Model {
		case "broken":
			http.Error(w, text, http.StatusInternalServerError)
			return
		case "web":
			if in.Labels != nil {
				f.t.Error("labels for a model with answers of its own")
			}
			scores[i] = []float64{0.99, 0.1, 0.2}
			if power(text) {
				scores[i][1] = 0.8
			}
			continue
		}
		for _, label := range in.Labels[i] {
			s := 0.1
			if power(label) {
				if power(text) {
					s = 0.9
				}
				f.mu.Lock()
				if f.labels[in.Model] == nil {
					f.labels[in.Model] = map[string]int{}
				}
				f.labels[in.Model][fmt.Sprintf("%s/%d", label, in.AtOnce)]++
				f.mu.Unlock()
			}
			scores[i] = append(scores[i], s)
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"scores": scores})
}

// TestReadyMade: the classifiers choose among the topics nearest to the stored
// vector and those of a comment's post, and comments without a name are
// counted by themselves, too.
func TestReadyMade(t *testing.T) {
	vectors := httptest.NewServer(&fitModels{t: t, asks: map[string]int{}})
	defer vectors.Close()
	models := &readyModels{t: t, labels: map[string]map[string]int{}}
	srv := httptest.NewServer(models)
	defer srv.Close()
	p, _, tax := trialPipeline(t, vectors.URL+"/v1/openai")
	st, ctx := p.Store, context.Background()
	power := topicAbout(t, tax.IDs(), "electric")
	at := time.Now().Add(-3 * time.Hour)
	var items []*core.Item
	var places []store.TrialText
	readings := [2]map[string]any{{}, {}}
	add := func(id, post, text string, first, second core.Result) {
		it := &core.Item{ContentID: id, Kind: core.KindPost, ThreadID: id, Platform: "facebook", SourceID: "fb:page:1", SourceName: "أخبار", AuthorKey: []byte{byte(len(items))},
			Text: text, Status: core.StatusVisible, Version: 1, CreatedAt: at, ObservedAt: at}
		route := core.RoutePost
		if post != "" {
			it.Kind, it.ThreadID, it.ParentID, route = core.KindComment, post, post, core.RouteComment
		}
		items = append(items, it)
		places = append(places, store.TrialText{ContentID: id, CreatedAt: at, Place: len(items), Route: route, Request: len(items)/4 + 1})
		readings[0][id], readings[1][id] = first, second
	}
	about := func(ids ...string) core.Result { return core.Result{Topics: ids} }
	named := about("other")
	named.Entities = []core.Entity{{Name: "فلان"}}
	for i := range 6 {
		post := fmt.Sprintf("fb:post:%d", i)
		add(post, "", fmt.Sprintf("انقطاع الكهرباء %d", i), about(power), about(power))
		add(fmt.Sprintf("fb:comment:%d", i), post, fmt.Sprintf("صحيح %d", i), about(power), about(power))
		// Its post was never read; one of today's readings found a name.
		add(fmt.Sprintf("fb:comment:9%d", i), "fb:post:99", fmt.Sprintf("شكراً %d", i), about("other"), named)
	}
	add("fb:post:99", "", "مبروك", about("other"), about("other"))
	if _, err := st.Ingest(ctx, items, p.Plan); err != nil {
		t.Fatal(err)
	}
	for _, it := range items[:len(items)-1] {
		if it.Kind != core.KindPost {
			continue
		}
		if ws, err := st.WriteResults(ctx, []store.ItemResult{{Item: *it, Route: core.RoutePost, InputHash: it.InputHash(), Result: about(power, "@korek", "no.longer.there"),
			Prov: core.Provenance{Provider: "fake", Model: "fake", AnalyzedAt: time.Now()}}}, store.RequestOutcome{}); err != nil || ws.Written != 1 {
			t.Fatal(ws, err)
		}
	}
	if err := st.SaveTrialTexts(ctx, "full", places); err != nil {
		t.Fatal(err)
	}
	for i, r := range readings {
		if err := st.SaveTrialRequest(ctx, "full", store.TrialRequest{Way: pipeline.TrialToday, Pass: i + 1, Request: 1, Model: "fake", Outcome: store.TrialOK}, r, false); err != nil {
			t.Fatal(err)
		}
	}

	c := specialistsAsk{run: "full", provider: "deepinfra", rerank: "own/fits", ready: srv.URL, wait: time.Minute, maxUSD: 1, allUSD: 15, pause: time.Millisecond}
	var b strings.Builder
	if err := c.measure(ctx, p, &b); err != nil {
		t.Fatal(err, b.String())
	}
	out := b.String()
	for _, want := range []string{
		`19 texts that today's model read twice \(7 posts, 12 comments; 6 comments without a name in both readings\)`,
		`topics beside today's \| comments without a name \| the topics of its post \| 6 texts \| one in common 100\.0 ± 0\.0, all the same 100\.0`,
		`topics beside today's \| comments \| the topics of its post \| 6 texts \|`,
		`topics by vectors \| comments without a name \| text as stored, topic's name \(the rerankers get these\) \| of 6 topics that both readings gave, among the nearest 5 / 10 / 20 / 40: 0\.0% / 0\.0% / 0\.0% / 0\.0%`,
		`topics to choose from \| posts \| 7 texts, 40\.0 topics each: the nearest and its post's \| of 6 topics that both readings gave, 100\.0% are among them \| comments whose post wasn't read: 0`,
		`topics to choose from \| comments \| 12 texts, 40\.5 topics each: the nearest and its post's \| of 6 topics that both readings gave, 100\.0% are among them \| comments whose post wasn't read: 6`,
		`topics to choose from \| comments without a name \| 6 texts, 41\.0 topics each`,
		`topics beside today's \| comments \| one, an English sentence, over 0\.5, at most three \| 12 texts \| of the nearest 5: one in common 100\.0 ± 0\.0, all the same 100\.0 .* \| of the nearest 40: one in common 100\.0`,
		`topics beside today's \| comments without a name \| all, the Arabic name, in two halves, over 0\.5, at most three \| 6 texts \| of the nearest 40: one in common 100\.0 ± 0\.0, all the same 100\.0`,
		`topics beside today's \| posts \| one, an Arabic sentence, the best two \| 7 texts \| of the nearest 5: one in common 85\.7`,
		`areas beside today's \| comments without a name \| web, learnt on the other half \| 6 texts \| the right area 100\.0`,
		`areas beside today's \| comments without a name \| web, by a list made by hand \| 6 texts \| the right area 0\.0`,
		`areas beside today's \| comments \| always the most frequent area \| 12 texts \| the right area 50\.0`,
		`speed \| comments \| web \| 12 texts, \d+\.\d a second`,
		`speed \| posts \| all, the Arabic name and the English one \| 7 texts, \d+\.\d a second`,
		`scores \| comments without a name \| one, the Arabic name \| 6 texts, 246 pairs, \d\.\d s a text \| topics both readings gave: 0\.90 / 0\.90 / 0\.90 \| topics neither gave: 0\.10 / 0\.10`,
		`gave up \| broken: status 500`,
		`cost of this run: \$0\.000`,
	} {
		if !regexp.MustCompile(want).MatchString(out) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	if regexp.MustCompile(`\p{Arabic}|own/fits|speed \| comments without`).MatchString(out) {
		t.Errorf("a text, a reranker or the same speed again in:\n%s", out)
	}
	// Each wording as it is meant, the English name with its Arabic one.
	pow, _ := tax.Get(power)
	for model, want := range map[string][]string{
		"all": {pow.AR + "/0", pow.AR + "/25", pow.AR + " (" + pow.EN + ")/0", pow.AR + " (" + pow.EN + ")/25"},
		"one": {pow.AR + "/0", "هذا النص يتحدث عن " + pow.AR + "/0", "This text is about " + pow.EN + "./0"},
	} {
		slices.Sort(want)
		if got := slices.Sorted(maps.Keys(models.labels[model])); !slices.Equal(got, want) {
			t.Errorf("%s was asked %q, want %q", model, got, want)
		}
	}

	// Without the server nothing is paid; and it is a run of its own.
	before, err := st.TrialSpend(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for what, edit := range map[string]func(*specialistsAsk){
		"no server":     func(c *specialistsAsk) { c.ready, c.wait = "http://127.0.0.1:1", 50*time.Millisecond },
		"with teachers": func(c *specialistsAsk) { c.teachers = "own/fits@none" },
		"with names":    func(c *specialistsAsk) { c.namesOnly = true },
	} {
		bad := c
		edit(&bad)
		if err := bad.measure(ctx, p, &b); err == nil {
			t.Errorf("%s: no error", what)
		}
	}
	if spent, err := st.TrialSpend(ctx); err != nil || spent != before {
		t.Errorf("it cost $%f, %v", spent-before, err)
	}
}
