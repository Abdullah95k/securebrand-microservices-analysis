package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// fitModels stands in for the server of the vectors and the rerankers. Two
// texts are alike when both are about electricity, or both about the internet.
type fitModels struct {
	t    *testing.T
	mu   sync.Mutex
	asks map[string]int
}

func about(text string) int {
	switch text = strings.ToLower(text); {
	case strings.Contains(text, "كهرباء"):
		return 1
	case strings.Contains(text, "internet"), strings.Contains(text, "إنترنت"):
		return 2
	}
	return 0
}

func (f *fitModels) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Model, Instruction        string
		Input, Queries, Documents []string
		Dimensions                int
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || r.Header.Get("Authorization") != "Bearer secret" {
		f.t.Errorf("%s: %v", r.URL.Path, err)
	}
	f.mu.Lock()
	f.asks[r.URL.Path]++
	n := f.asks[r.URL.Path]
	f.mu.Unlock()
	switch r.URL.Path {
	case "/v1/openai/embeddings":
		if in.Model != "Qwen/Qwen3-Embedding-8B" || in.Dimensions != 1024 {
			f.t.Errorf("vectors of %s, %d values", in.Model, in.Dimensions)
		}
		if n == 1 { // once it has no time
			http.Error(w, "later", http.StatusServiceUnavailable)
			return
		}
		var data []any
		for i, text := range in.Input {
			if strings.HasPrefix(text, "Instruct: ") != strings.Contains(text, "\nQuery:") || strings.Contains(text, "Query: ") {
				f.t.Errorf("a search looks like %q", text)
			}
			v := make([]float32, 4)
			v[about(text)] = 1
			data = append(data, map[string]any{"index": i, "embedding": v})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "usage": map[string]any{"total_tokens": 1000}})
	case "/v1/inference/own/fits":
		if len(in.Queries) != 40 || len(in.Documents) != 40 || in.Instruction == "" {
			f.t.Errorf("%d texts, %d topics, %q", len(in.Queries), len(in.Documents), in.Instruction)
		}
		scores := make([]float64, len(in.Documents))
		for i, d := range in.Documents {
			scores[i] = 0.1
			if a := about(in.Queries[i]); a > 0 && a == about(d) {
				scores[i] = 0.95
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"scores": scores, "input_tokens": 5000, "inference_status": map[string]any{"cost": 0.002}})
	default:
		http.Error(w, `{"error":{"code":"model_not_found","message":"الكهرباء"}}`, http.StatusNotFound)
	}
}

// TestSpecialists: what a comment is about stands in its post, so only the
// vectors that have the post find it; a name is found by our list, or only in
// the post, or nowhere. Counts only, and nothing is kept but the cost.
func TestSpecialists(t *testing.T) {
	srvOf := &fitModels{t: t, asks: map[string]int{}}
	srv := httptest.NewServer(srvOf)
	defer srv.Close()
	p, _, tax := trialPipeline(t, srv.URL+"/v1/openai", "own/fits", "own/gone")
	st, ctx := p.Store, context.Background()
	p.SetEntities(entities.New([]entities.Entity{{ID: "asiacell", Name: "Asiacell", Type: "brand"}, {ID: "zain", Name: "Zain", Type: "brand"}, {ID: "korek", Name: "Korek", Type: "brand"}},
		[]entities.Alias{{Alias: "آسياسيل", EntityID: "asiacell"}, {Alias: "زين", EntityID: "zain", Ambiguous: true}, {Alias: "كورك", EntityID: "korek"}}, nil))
	power := topicAbout(t, tax.IDs(), "electric")
	at := time.Now().Add(-3 * time.Hour)
	var items []*core.Item
	var places []store.TrialText
	readings := [2]map[string]any{{}, {}}
	add := func(it core.Item, first, second core.Result) {
		it.Platform, it.SourceID, it.AuthorKey, it.Status, it.Version = "facebook", "fb:page:1", []byte{byte(len(items))}, core.StatusVisible, 1
		it.CreatedAt, it.ObservedAt = at, at
		items = append(items, &it)
		route := core.RouteComment
		if it.Kind == core.KindPost {
			route = core.RoutePost
		}
		places = append(places, store.TrialText{ContentID: it.ContentID, CreatedAt: at, Place: len(items), Route: route, Request: len(items)/3 + 1})
		readings[0][it.ContentID], readings[1][it.ContentID] = first, second
	}
	name := func(id, mood string) core.Entity { return core.Entity{ID: id, Name: id, Sentiment: mood} }
	for i := range 6 {
		post := fmt.Sprintf("fb:post:%d", 100+i)
		add(core.Item{ContentID: post, Kind: core.KindPost, ThreadID: post, SourceName: "أخبار", Text: fmt.Sprintf("انقطاع الكهرباء عن مكتب كورك %d", i)},
			core.Result{Topics: []string{power}, Sentiment: "negative", Entities: []core.Entity{name("korek", "neutral")}},
			core.Result{Topics: []string{power}, Sentiment: "negative", Entities: []core.Entity{name("korek", "neutral")}})
		// "زين" means "fine" here, and neither reading took it for a name.
		add(core.Item{ContentID: fmt.Sprintf("fb:comment:%d", i), Kind: core.KindComment, ThreadID: post, ParentID: post, Text: fmt.Sprintf("زين، آسياسيل أحسن %d", i)},
			core.Result{Topics: []string{power}, Sentiment: "positive", Entities: []core.Entity{name("asiacell", "positive"), name("korek", "negative"), {Name: "فلان", Sentiment: "neutral"}}},
			core.Result{Topics: []string{power, "other"}, Sentiment: "positive", Entities: []core.Entity{name("asiacell", "positive"), name("korek", "positive"), {Name: "فلان", Sentiment: "neutral"}}})
	}
	// Read once only: not measured.
	add(core.Item{ContentID: "fb:post:900", Kind: core.KindPost, ThreadID: "fb:post:900", Text: "خبر"}, core.Result{Topics: []string{"other"}}, core.Result{})
	delete(readings[1], "fb:post:900")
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
	if err := st.SaveTrialRequest(ctx, "full", store.TrialRequest{Way: "own/good", Pass: 1, Request: 1, Model: "own/good", Outcome: store.TrialOK},
		map[string]any{"fb:post:100": core.Result{Topics: []string{"other"}}}, false); err != nil {
		t.Fatal(err)
	}

	c := specialistsAsk{run: "full", provider: "deepinfra", rerank: "own/fits, own/gone", maxUSD: 1, allUSD: 15, pause: time.Millisecond}
	var b strings.Builder
	if err := c.measure(ctx, p, &b); err != nil {
		t.Fatal(err, b.String())
	}
	out := b.String()
	for _, want := range []string{
		`001  run full: expected cost at most about \$\d\.\d\d, and it stops at \$1\.00; all trials so far \$1\.00 of \$15\.00`,
		`12 texts that today's model read twice \(6 posts, 6 comments; 0 comments without a name in both readings\); \d+ topics without "other", 3 names on our list`,
		`topics by vectors \| comments \| text as stored, topic's name \| of 6 topics that both readings gave, among the nearest 5 / 10 / 20 / 40: 0\.0% / 0\.0% / 0\.0% / 0\.0%`,
		`topics by vectors \| comments \| text with its post, topic's name \(the rerankers get these\) \| of 6 topics that both readings gave, among the nearest 5 / 10 / 20 / 40: 100\.0% / 100\.0% / 100\.0% / 100\.0% \| of 6 texts, all of these: 100\.0%.* \| of 6 texts, every topic that either reading gave: 100\.0%`,
		`topics by vectors \| posts \| text as stored, topic's name \(the rerankers get these\) \| of 6 topics`,
		`topics beside today's \| comments \| today's model again \| 6 texts \| one in common 100\.0 ± 0\.0, all the same 0\.0 ± 0\.0, an area in common 100\.0 ± 0\.0, of today's 6 topics 100\.0%, others besides 6`,
		`topics beside today's \| posts \| own/good \| 1 texts \| one in common 0\.0, all`,
		`topics beside today's \| posts \| vectors alone, the best three \| 6 texts`,
		`topics beside today's \| comments \| own/fits, over 0\.9, at most three \| 6 texts \| of the nearest 5: one in common 100\.0.* \| of the nearest 10: one in common 100\.0.* \| of the nearest 20: one in common 100\.0.* \| of the nearest 40: one`,
		`scores \| comments \| own/fits \| 6 texts, 240 pairs, \d\.\d s a text \| topics both readings gave: 0\.95 / 0\.95 / 0\.95 \| topics neither gave: 0\.10 / 0\.10 / `,
		`gave up \| own/gone: embed: status 404 \(model_not_found\)`,
		`names \| posts \| 6 texts \| of 6 names on our list that both readings gave, code finds in the text 100\.0% by a clear name and 0\.0% by an ambiguous one; only around it 0\.0%; nowhere 0\.0%`,
		`names \| comments \| 6 texts \| of 12 names on our list that both readings gave, code finds in the text 50\.0% by a clear name and 0\.0% by an ambiguous one; only around it 50\.0%; nowhere 0\.0%`,
		`names \| comments \| both readings gave it, the text hasn't the name \| brand: 6 only around the text, 0 nowhere`,
		`names \| comments \| code finds 6 by a clear name: 0 of them one reading gave, 0 neither \| 6 by an ambiguous one: 0 one reading, 6 neither`,
		`names \| comments \| clear finds that neither reading gave \| brand: 0 of 6`,
		`names \| comments \| clear finds that neither reading gave \| one word of 6 or more: 0 of 6`,
		`names \| posts \| clear finds that neither reading gave \| 0 different names, the ten most frequent are 0 of the 0`,
		`names \| comments \| names of our list in today's first reading: 12`,
		`names \| comments \| names that both readings gave and our list doesn't have: 6`,
		`names \| comments \| all the same as today's first reading: today's again 100\.0 ± 0\.0 \| code, clear names 0\.0 ± 0\.0 \| code, all it finds 0\.0`,
		`names \| comments \| mood toward the names both gave: the same as the whole text's 50\.0%, the same in both readings 50\.0%`,
		`cost of this run: \$0\.02\d`,
	} {
		if !regexp.MustCompile(want).MatchString(out) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "followed by a client") {
		t.Errorf("the portal has sent no name, and our list marks none:\n%s", out)
	}
	// A log may sort its lines: each has its number. No text, no name.
	for i, l := range strings.Split(strings.TrimSpace(out), "\n") {
		if !strings.HasPrefix(l, fmt.Sprintf("%03d  ", i+1)) {
			t.Errorf("line %d: %s", i+1, l)
		}
	}
	if regexp.MustCompile(`\p{Arabic}|(?i)korek|asiacell|zain`).MatchString(out) {
		t.Errorf("a text or a name in:\n%s", out)
	}
	// Only the cost is kept, beside the run and not in it.
	spent, err := st.TrialSpend(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var kept float64
	var n int
	if err := st.DB.QueryRow(ctx, `SELECT sum(cost_usd), count(*) FROM analysis.model_trial_requests WHERE run = 'specialists:full'`).Scan(&kept, &n); err != nil {
		t.Fatal(err)
	}
	// The topics as names and as searches, the texts in four forms, and each
	// text for the reranker.
	want := 2*((len(tax.IDs())-1+63)/64) + 4 + 12
	if math.Abs(spent-1-kept) > 1e-9 || kept < 0.024 || n != want {
		t.Errorf("all trials $%f, this one $%f in %d requests, want %d", spent, kept, n, want)
	}
	if rs, err := st.TrialReadings(ctx, "specialists:full"); err != nil || len(rs) != 0 {
		t.Errorf("%d readings kept, %v", len(rs), err)
	}

	// The names alone: the same lines, nobody is asked and nothing is paid. By
	// now the portal has sent a client's names.
	if _, err := st.StoreNameSet(ctx, store.NameSet{EventID: "e1", SentAt: time.Now(), Names: []string{"آسياسيل", "asia"}}); err != nil {
		t.Fatal(err)
	}
	alone, before := specialistsAsk{run: "full", namesOnly: true}, srvOf.asks["/v1/openai/embeddings"]
	b.Reset()
	if err := alone.measure(ctx, p, &b); err != nil {
		t.Fatal(err)
	}
	if got := b.String(); !strings.Contains(got, "001  run full: only the names, at no cost") || !strings.Contains(got, "| code finds 6 by a clear name: 0") ||
		!strings.Contains(got, "names | comments | clear finds that neither reading gave | followed by a client: 0 of 6\n") || regexp.MustCompile(`\p{Arabic}|(?i)asia`).MatchString(got) ||
		strings.Contains(got, "by vectors") || srvOf.asks["/v1/openai/embeddings"] != before {
		t.Errorf("the names alone:\n%s", got)
	}
	if again, err := st.TrialSpend(ctx); err != nil || again != spent {
		t.Errorf("it cost $%f, %v", again-spent, err)
	}

	// The run ends at its own limit, and says what was measured until then:
	// the vectors cost $0.00022, each text for the reranker $0.002.
	short := c
	short.maxUSD = 0.0005
	b.Reset()
	if err := short.measure(ctx, p, &b); err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`gave up \| own/fits: the money for this run is used up`).MatchString(b.String()) || !strings.Contains(b.String(), "scores | posts | own/fits | ") ||
		strings.Contains(b.String(), "own/fits | 6 texts") {
		t.Errorf("at its limit:\n%s", b.String())
	}

	// The limits hold before anything is asked, and no run is made up.
	asked := srvOf.asks["/v1/openai/embeddings"]
	for what, edit := range map[string]func(*specialistsAsk){
		"no money":          func(c *specialistsAsk) { c.maxUSD = 0 },
		"above all trials'": func(c *specialistsAsk) { c.allUSD = 1 },
		"no such run":       func(c *specialistsAsk) { c.run = "none" },
		"no price":          func(c *specialistsAsk) { c.rerank = "own/free" },
		"no provider":       func(c *specialistsAsk) { c.provider = "anthropic" },
	} {
		bad := c
		edit(&bad)
		if err := bad.measure(ctx, p, &b); err == nil {
			t.Errorf("%s: no error", what)
		}
	}
	if got := srvOf.asks["/v1/openai/embeddings"]; got != asked {
		t.Errorf("%d requests were sent all the same", got-asked)
	}
}

func topicAbout(t *testing.T, ids []string, word string) string {
	t.Helper()
	for _, id := range ids {
		if strings.Contains(id, ".") && strings.Contains(id, word) {
			return id
		}
	}
	t.Fatalf("no topic about %s", word)
	return ""
}
