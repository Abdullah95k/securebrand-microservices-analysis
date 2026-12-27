package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/registry"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
)

// wordVector is a stand-in model: texts sharing words are near each other.
// Blind, it sees the first letters only, so it finds little.
func wordVector(text string, blind bool) []float32 {
	v := make([]float32, 1024)
	v[0] = 0.01
	words := strings.Fields(text)
	if blind {
		words = []string{string([]rune(text)[:1])}
	}
	for _, w := range words {
		h := fnv.New32a()
		_, _ = h.Write([]byte(w))
		v[h.Sum32()%512]++
	}
	return v
}

// madeText is n made-up words of its own for each seed.
func madeText(seed, from, n int) string {
	letters := []rune("ابتثجحخدذرزسشصضطظعغفقكلمنهوي")
	var words []string
	for i := from; i < from+n; i++ {
		h := fnv.New64a()
		_, _ = fmt.Fprintf(h, "%d/%d", seed, i)
		x := h.Sum64()
		var w []rune
		for range 6 {
			w = append(w, letters[x%uint64(len(letters))])
			x /= uint64(len(letters))
		}
		words = append(words, string(w))
	}
	return strings.Join(words, " ")
}

// TestVectorsCheck: pictures, comments and halves find their own texts with
// a model that sees words; what is printed holds counts only, the outside
// model's cost is on the day's bill, and nothing is asked of it above the
// limit or while our own server fails. Asked side by side it gets no more
// requests at once than allowed and its instruction before searches only,
// and its errors don't bring a text into the log.
func TestVectorsCheck(t *testing.T) {
	retryAfter = time.Millisecond
	db := testenv.Postgres(t)
	ctx := context.Background()
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	var asked, atOnce, most, searches, plain atomic.Int64
	var refusing atomic.Bool
	const instruct = "Instruct: find it\nQuery:"
	outside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Input          []string
			Dimensions     int
			EncodingFormat string `json:"encoding_format"`
		}
		for n := atOnce.Add(1); n > most.Load(); {
			most.Store(n)
		}
		defer atOnce.Add(-1)
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || r.Header.Get("Authorization") != "Bearer k" || in.Dimensions != 1024 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if asked.Add(1) == 1 {
			http.Error(w, "busy", http.StatusTooManyRequests) // tried again
			return
		}
		if refusing.Load() {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_ = json.NewEncoder(w).Encode(map[string]any{"detail": []map[string]any{{"type": "string_too_long", "input": in.Input[0]}}})
			return
		}
		type d struct {
			Index     int `json:"index"`
			Embedding any `json:"embedding"`
		}
		var out struct {
			Data  []d            `json:"data"`
			Usage map[string]int `json:"usage"`
		}
		for i, text := range in.Input {
			text, search := strings.CutPrefix(text, instruct)
			if search {
				searches.Add(1)
			} else {
				plain.Add(1)
			}
			v := wordVector(text, true)
			if in.EncodingFormat != "base64" {
				out.Data = append(out.Data, d{i, v})
				continue
			}
			b := make([]byte, 0, 4*len(v))
			for _, x := range v {
				b = binary.LittleEndian.AppendUint32(b, math.Float32bits(x))
			}
			out.Data = append(out.Data, d{i, b})
		}
		out.Usage = map[string]int{"prompt_tokens": 1000, "total_tokens": 1000}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer outside.Close()
	var broken atomic.Bool
	ours := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			return
		}
		if broken.Load() {
			http.Error(w, "no vectors", http.StatusInternalServerError)
			return
		}
		var in struct{ Inputs []string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		var out [][]float32
		for _, text := range in.Inputs {
			out = append(out, wordVector(text, false))
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer ours.Close()

	full, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	pc := full.Analysis.Providers["openai"]
	pc.BaseURL, pc.APIKey = outside.URL, "k"
	full.Analysis.Providers["openai"] = pc
	tax, err := taxonomy.Load("")
	if err != nil {
		t.Fatal(err)
	}
	st := store.New(db, time.UTC)
	reg, _ := registry.New(nil)
	a := &app.App{Cfg: full, DB: db, Store: st, Pipeline: pipeline.New(st, reg, tax, full.Analysis, nil)}

	at := time.Now().Add(-3 * time.Hour)
	var items []*core.Item
	for i := range 40 {
		post := fmt.Sprintf("ig:post:%d", i)
		p := &core.Item{ContentID: post, Platform: "instagram", Kind: core.KindPost, SourceID: fmt.Sprintf("ig:page:%d", i%20), ThreadID: post,
			AuthorKey: []byte{1}, CreatedAt: at, ObservedAt: at, Text: madeText(i, 0, 70) + " " + madeText(i, 0, 10), Status: core.StatusVisible, Version: 1}
		c := *p
		c.ContentID, c.Kind, c.ParentID, c.AuthorKey = fmt.Sprintf("ig:comment:%d", i), core.KindComment, post, []byte{2, byte(i)}
		c.Text = madeText(i, 5, 10)
		items = append(items, p, &c)
	}
	if _, err := st.Ingest(ctx, items, a.Pipeline.Plan); err != nil {
		t.Fatal(err)
	}
	for i := range 40 {
		if _, err := db.Exec(ctx, `INSERT INTO analysis.media_analyses (media_id, owner_content_id, platform, kind, analyzed_at, provider, model,
			prompt_version, taxonomy_version, text_in_image, result) VALUES ($1, $2, 'instagram', 'image', now(), 'p', 'm', '1', '1', $3, '{}')`,
			fmt.Sprintf("m%d", i), fmt.Sprintf("ig:post:%d", i), madeText(i, 20, 10)); err != nil {
			t.Fatal(err)
		}
	}

	c := vectorCheck{questions: 30, texts: 40, urls: urls{ours.URL}, values: lengths{1024, 512}, provider: "openai", model: "text-embedding-3-large",
		batch: 128, atOnce: 1, maxUSD: 0.5, wait: time.Second}
	var b strings.Builder
	if err := c.run(ctx, a, &b); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, set := range []string{"text in a picture, its post", "comment, its post", "first half of a post, its second"} {
		if !strings.Contains(out, set) {
			t.Errorf("no line for %q", set)
		}
	}
	if n := strings.Count(out, "100.0"); n < 12 {
		t.Errorf("our stand-in finds every text at both lengths, first and in the first 10; 100.0 stands there %d times:\n%s", n, out)
	}
	for _, it := range items {
		if w := strings.Fields(it.Text)[0]; strings.Contains(out, w) || strings.Contains(out, it.ContentID) {
			t.Fatalf("a text or an ID is printed:\n%s", out)
		}
	}
	var calls int
	var usd float64
	if err := db.QueryRow(ctx, `SELECT count(*), sum(cost_usd)::float8 FROM analysis.provider_requests WHERE route = 'embed'`).Scan(&calls, &usd); err != nil {
		t.Fatal(err)
	}
	if want := float64(calls) * 1000 * 0.13 / 1e6; calls == 0 || calls != int(asked.Load())-1 || usd < want*0.99 || usd > want*1.01 {
		t.Errorf("%d requests on the bill of %d answered, $%f", calls, asked.Load()-1, usd)
	}

	if !strings.Contains(out, "1 refused as too many (429), 0 failed otherwise") || !strings.Contains(out, "vectors as bytes (base64): yes, the same ones") ||
		most.Load() != 1 || searches.Load() != 0 {
		t.Errorf("how it answered, %d at once, %d searches:\n%s", most.Load(), searches.Load(), out)
	}

	// Another service: four requests at once, and an instruction before a
	// search.
	a.Cfg.Analysis.Providers["other"] = config.Provider{Kind: "openai_compat", BaseURL: outside.URL, APIKey: "k"}
	a.Cfg.Analysis.Pricing["Some/Model-8B"] = config.ModelPrice{Input: 0.01}
	other := c
	other.provider, other.model, other.queryPrefix, other.batch, other.atOnce = "other", "Some/Model-8B", instruct, 3, 4
	plain.Store(0)
	b.Reset()
	if err := other.run(ctx, a, &b); err != nil {
		t.Fatal(err)
	}
	out = b.String()
	if !strings.Contains(out, "Some/Model-8B, as searches, texts ") || most.Load() < 2 || most.Load() > 4 || searches.Load() != 90 || plain.Load() != 78 {
		t.Errorf("%d at once, %d searches, %d texts:\n%s", most.Load(), searches.Load(), plain.Load(), out)
	}
	refusing.Store(true)
	before := asked.Load()
	err = other.run(ctx, a, &b)
	if err == nil || err.Error() != "Some/Model-8B: embed: status 422 (string_too_long)" || asked.Load() > before+4 {
		t.Errorf("refused, and not asked again: %v, %d requests", err, asked.Load()-before)
	}
	refusing.Store(false)

	before = asked.Load()
	broken.Store(true)
	if err := c.run(ctx, a, &b); err == nil || !strings.Contains(err.Error(), "our own server") {
		t.Errorf("our own server fails: %v", err)
	}
	broken.Store(false)
	c.maxUSD = 0.0001
	if err := c.run(ctx, a, &b); err == nil || !strings.Contains(err.Error(), "above --max-usd") {
		t.Errorf("above the limit: %v", err)
	}
	c.maxUSD = 0.5
	a.Pipeline.Budget.DailyUSD = 0.0001
	if err := c.run(ctx, a, &b); err == nil || !strings.Contains(err.Error(), "budget") {
		t.Errorf("no room in the day's budget: %v", err)
	}
	// Our own models alone, the second compared with the first: no key and no
	// bill. The second is told which texts are searches, and gives fewer
	// values than asked for.
	delete(a.Cfg.Analysis.Providers, "openai")
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			_, _ = w.Write([]byte(`{"model": "second", "queries": true}`))
			return
		}
		var in struct {
			Inputs     []string
			PromptName string `json:"prompt_name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		var out [][]float32
		for _, text := range in.Inputs {
			v := wordVector(text, false)[:600]
			if in.PromptName != "query" {
				v[599] = 0.5
			}
			out = append(out, v)
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer second.Close()
	c.urls, c.oursOnly = urls{ours.URL, second.URL}, true
	b.Reset()
	if err := c.run(ctx, a, &b); err != nil {
		t.Fatal(err)
	}
	out = b.String()
	if !strings.Contains(out, "points more than our own") || !strings.Contains(out, "second, as searches, texts") || strings.Contains(out, "paid") ||
		strings.Count(out, "+0.0 (+0.0 to +0.0)") != 6 || !regexp.MustCompile(`(?m)^comment, its post +\d+ +\d+ +600 +second +100\.0 +100\.0`).MatchString(out) {
		t.Errorf("two models of our own:\n%s", out)
	}

	// The speed alone.
	var sp strings.Builder
	s := vectorSpeed{url: ours.URL, texts: 30, batch: 7, wait: time.Second}
	if err := s.run(ctx, a, &sp); err != nil {
		t.Fatal(err)
	}
	if out := sp.String(); !strings.Contains(out, "comments: 30 (") || !strings.Contains(out, "posts: 10 (") || strings.Count(out, "a second") != 2 {
		t.Errorf("the speed:\n%s", out)
	}
	for _, it := range items {
		if strings.Contains(sp.String(), strings.Fields(it.Text)[0]) || strings.Contains(sp.String(), it.ContentID) {
			t.Fatalf("a text or an ID is printed:\n%s", sp.String())
		}
	}
	broken.Store(true)
	if err := s.run(ctx, a, &sp); err == nil || !strings.Contains(err.Error(), "our own server") {
		t.Errorf("our own server fails: %v", err)
	}
	if asked.Load() != before {
		t.Errorf("the outside model was asked %d times more", asked.Load()-before)
	}
}
