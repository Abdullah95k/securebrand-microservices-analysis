package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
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
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/media"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/fake"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/registry"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/writing"
)

// openModels stands in for the server of the open models. "own/good" reads
// like today's model, but calls every text negative; "own/loose" gives JSON
// only when no schema is enforced; "own/strict-no" is refused the schema and
// repeats what it was sent; "own/single" is asked for each label on its own;
// "own/down" has no server.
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
	case model == "own/single":
		// Asked for each label on its own, it finds the advertising.
		if !strings.Contains(string(b), `"spam":{"type":"boolean"}`) || !strings.Contains(system, "answer each with true or false") {
			o.t.Error("not asked for each label on its own")
		}
		text = strings.ReplaceAll(text, `"flags":[]`, `"cs":false,"sarcasm":false,"spam":true,"hate":false,"threat":false,"harass":false,"urgent":false,"ad":"ad_own","flags":[]`)
	case model == "own/loose" && enforced:
		text = "I think that"
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"model": model,
		"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"content": text, "reasoning_content": "Well, let me think"}}},
		"usage":   map[string]any{"prompt_tokens": 1000, "completion_tokens": 100, "prompt_tokens_details": map[string]any{"cached_tokens": 400}, "estimated_cost": 0.01}})
}

// trialPipeline is a pipeline whose own model is a stand-in, with the server
// of the other models at url.
func trialPipeline(t *testing.T, url string, models ...string) (*pipeline.Pipeline, *fake.Provider, *taxonomy.Taxonomy) {
	t.Helper()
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
	pc := cfg.Providers["deepinfra"]
	pc.BaseURL, pc.APIKey = url, "secret"
	cfg.Providers["deepinfra"] = pc
	for _, m := range append(models, "fake") {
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
	return pipeline.New(st, reg, tax, cfg, nil), today, tax
}

func TestModels(t *testing.T) {
	models := &openModels{t: t, seen: map[string][]map[string]any{}}
	srv := httptest.NewServer(models)
	defer srv.Close()
	p, today, tax := trialPipeline(t, srv.URL, "own/good", "own/loose", "own/strict-no", "own/single", "own/down")
	st, db, ctx := p.Store, p.Store.DB, context.Background()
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

	c := modelsAsk{run: "t1", models: "own/good@none, own/loose@nothink,own/strict-no,own/down,own/good@low:4,own/single@none+single", provider: "deepinfra",
		comments: 48, posts: 32, perPost: 20, days: 3, seed: 1, maxUSD: 15, temperature: 0.2}
	var b strings.Builder
	if err := c.ask(ctx, p, nil, &b); err != nil {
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
		"mood 100.0 ± 0.0 0.0 ± 0.0", "intent 100.0 ± 0.0 100.0 ± 0.0", "spam 0: 0, +0",
		"mood, where neither says mixed 100.0 ± 0.0 0.0 ± 0.0", "mixed 0: 0, +0",
		fmt.Sprintf("own/single@none+single %d %d 0 0 0 0 0 24 24 0", groups, groups),
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	// DeepInfra's own figure for the cost; thinking it shows but doesn't count.
	// The seconds are this machine's.
	if cost := fmt.Sprintf(`%d %d %d %d \d+\.\d \d+\.\d \$%.3f \$`, 600*groups, 400*groups, 100*groups, 4*groups, 0.01*float64(groups)); !regexp.MustCompile(cost).MatchString(out) {
		t.Errorf("no %s in:\n%s", cost, b.String())
	}
	for _, row := range []string{"spam", "advertising"} { // only own/single, the last one, says so
		if !regexp.MustCompile(row + `( 0: 0, \+0)+ 0: 0, \+24`).MatchString(out) {
			t.Errorf("%s isn't found by the model asked for each label on its own:\n%s", row, b.String())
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
	for _, r := range models.seen["own/single"] {
		if n := r["max_tokens"].(float64); n < 2600 || n > 16000 || n == 16000 && groups > 3 {
			t.Errorf("asked for each label on its own with max_tokens %v", n)
		}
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
	if err := c.ask(ctx, p, nil, io.Discard); err != nil {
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
	if err := c.ask(ctx, p, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "above --max-usd") {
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
	if err := pairs.score(ctx, &b, st, line); err != nil {
		t.Fatal(err)
	}
	if got := regexp.MustCompile(`(\d+) better, 0 today's better, 0 as good`).FindAllString(b.String(), -1); len(got) != 2 {
		t.Errorf("score:\n%s", b.String())
	}
	if err := pairs.score(ctx, io.Discard, st, "m000000 1A"); err == nil {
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

// pictureFiles is the storage of a test: a file for each key but "gone".
type pictureFiles struct{ png []byte }

func (f pictureFiles) Fetch(_ context.Context, _, key string, _ int64, dst io.Writer) (int64, error) {
	if key == "gone" {
		return 0, media.ErrGone
	}
	n, err := dst.Write(f.png)
	return int64(n), err
}

// trialPosts are n posts with a picture each, every other one TikTok's.
func trialPosts(n int) (posts []*core.Item, jobs []*core.MediaJob) {
	at := time.Now().Add(-3 * time.Hour)
	for i := range n {
		platform, code := "facebook", "fb"
		if i%2 == 1 {
			platform, code = "tiktok", "tt"
		}
		post := fmt.Sprintf("%s:post:%d", code, 100000000000000+i)
		posts = append(posts, &core.Item{ContentID: post, Platform: platform, Kind: core.KindPost, SourceID: code + ":page:1", ThreadID: post,
			AuthorKey: []byte{1}, CreatedAt: at, ObservedAt: at, Text: fmt.Sprint("افتتاح جسر رقم ", i), Status: core.StatusVisible, Version: 1})
		jobs = append(jobs, &core.MediaJob{MediaID: fmt.Sprintf("%s:media:%d", code, i), OwnerContentID: post, Platform: platform, SourceID: code + ":page:1",
			Kind: "photo", Bucket: "b", Key: "k", DeleteAfter: time.Now().Add(72 * time.Hour), AckFormat: core.AckFB})
	}
	return posts, jobs
}

func TestModelsPictures(t *testing.T) {
	var mu sync.Mutex
	asked := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string
			Messages []struct{ Content json.RawMessage }
			Format   struct{ Type string } `json:"response_format"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if user := string(req.Messages[1].Content); !strings.Contains(user, "data:image/jpeg;base64,") || !strings.Contains(user, "افتتاح جسر") {
			t.Errorf("asked %.300s", user)
		}
		mu.Lock()
		asked[req.Model+" "+req.Format.Type]++
		tired := req.Model == "own/tires" && asked[req.Model+" "+req.Format.Type] > 3
		mu.Unlock()
		if tired {
			http.Error(w, "no", 404)
			return
		}
		text := `{"ocr":"خصم كبير","desc":"x","people":2,"sent":"positive","conf":80,"topics":["other"],"flags":[]}`
		if req.Model == "own/loose" && req.Format.Type == "json_schema" {
			text = "A bridge."
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"content": text}}},
			"usage": map[string]any{"prompt_tokens": 1000, "completion_tokens": 50, "estimated_cost": 0.01}})
	}))
	defer srv.Close()
	p, today, _ := trialPipeline(t, srv.URL, "own/good", "own/loose", "own/tires")
	today.Media = func(provider.Request) string {
		return `{"ocr":"خصم كبير جدا اليوم","desc":"x","people":3,"sent":"negative","conf":80,"topics":["other"],"flags":[]}`
	}
	st, ctx := p.Store, context.Background()
	posts, jobs := trialPosts(8)
	// Never asked about: a video, an account's own picture, a file that is
	// gone, a picture whose post isn't stored.
	for name, edit := range map[string]func(*core.MediaJob){
		"video": func(j *core.MediaJob) { j.Kind = "video" }, "own": func(j *core.MediaJob) { j.Role = "profile_picture" },
		"gone": func(j *core.MediaJob) { j.Key = "gone" }, "early": func(j *core.MediaJob) { j.OwnerContentID = "fb:post:999" },
	} {
		j := *jobs[0]
		j.MediaID = "fb:media:" + name
		edit(&j)
		jobs = append(jobs, &j)
	}
	if _, err := st.Ingest(ctx, posts, p.Plan); err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertMediaJobs(ctx, jobs, "analysis"); err != nil {
		t.Fatal(err)
	}
	// Some were read already.
	if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET state = 'done' WHERE platform = 'facebook'`); err != nil {
		t.Fatal(err)
	}
	var img bytes.Buffer
	if err := png.Encode(&img, image.NewRGBA(image.Rect(0, 0, 300, 200))); err != nil {
		t.Fatal(err)
	}
	c := modelsAsk{run: "p1", models: "own/good@none,own/loose@none", provider: "deepinfra", pictures: 100, perPost: 20, days: 3, seed: 1, maxUSD: 15}
	var b strings.Builder
	if err := c.ask(ctx, p, pictureFiles{img.Bytes()}, &b); err != nil {
		t.Fatal(err, b.String())
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	for _, want := range []string{
		"8 pictures to ask about; 2 others passed over", "run p1: 8 pictures (facebook 4, tiktok 4)",
		"[1] today's, fake 8 8 0 0 0 0 0 8 8 0", "[2] today's again 8 8",
		"[3] own/good@none 8 8 0 0 0 0 0 8 8 0", "[4] own/loose@none 3 0 3 0 0 0 0 3 0 0", "[5] own/loose@none (free) 8 8",
		"pictures 8 8 8", "mood 100.0 ± 0.0 0.0 ± 0.0 0.0 ± 0.0", "people in it, or none 100.0 ± 0.0 100.0 ± 0.0",
		"words of the writing 32: 100.0%, +0 32: 50.0%, +0", "topics 8: 100.0%, +0 8: 100.0%, +0",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	for _, no := range []string{"خصم", "جسر", ":media:", ":post:", "secret"} {
		if strings.Contains(b.String(), no) {
			t.Errorf("%q is in:\n%s", no, b.String())
		}
	}
	if asked["own/loose json_object"] != 8 || asked["own/good json_schema"] != 8 {
		t.Errorf("asked %v", asked)
	}
	// Nothing of it is a result, a cost of the day, or an acknowledgement.
	count := func(q string) (n int) {
		t.Helper()
		if err := st.DB.QueryRow(ctx, q).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(`SELECT (SELECT count(*) FROM analysis.media_analyses) + (SELECT count(*) FROM analysis.provider_requests)
		+ (SELECT count(*) FROM analysis.outbox) + (SELECT count(*) FROM analysis.media_jobs WHERE tries > 0)`); n != 0 {
		t.Errorf("the test left %d traces outside its tables", n)
	}
	// Our own reader goes on with the same run: it reads the same pictures,
	// larger, and gives their writing only.
	sent, broken := 0, 1
	reader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			return
		}
		if broken > 0 {
			broken--
			http.Error(w, "no", 500)
			return
		}
		if c, err := jpeg.DecodeConfig(r.Body); err != nil || c.Width != writingSide {
			t.Errorf("our reader got a picture of %d: %v", c.Width, err)
		}
		if sent++; sent == 8 {
			w.WriteHeader(http.StatusUnsupportedMediaType)
			return
		}
		_, _ = io.WriteString(w, `{"reader":"stand-in","text":"خصم كبير\n٥٠ off"}`)
	}))
	defer reader.Close()
	var large bytes.Buffer
	if err := png.Encode(&large, image.NewGray(image.Rect(0, 0, 2500, 1000))); err != nil {
		t.Fatal(err)
	}
	own := c
	own.writing = &writing.Client{URL: reader.URL}
	b.Reset()
	if err := own.ask(ctx, p, pictureFiles{large.Bytes()}, &b); err != nil {
		t.Fatal(err, b.String())
	}
	out = strings.Join(strings.Fields(b.String()), " ")
	for _, want := range []string{
		"our own reader: read 7 pictures, 0 it had before, 1 it couldn't open", "[6] writing:stand-in 7 7 0 0 0 0 0 7 7 0",
		// The other tables are as before: it isn't in them.
		"words of the writing 32: 100.0%, +0 32: 50.0%, +0", "pictures 8 8 8",
		// Today's four words, of which ours read two, and two more.
		"[1] - 32: 100.0%, +0 32: 50.0%, +0 32: 50.0%, +0 28: 50.0%, +14",
		"[6] 28: 50.0%, +14 28: 50.0%, +14 28: 50.0%, +0 28: 50.0%, +0 -",
		// Two words both today's and the good one read.
		"all 16: 100.0% 16: 100.0% 16: 100.0% 16: 100.0% 14: 100.0%", "Arabic words 16: 100.0%", "numbers 0: - 0: -",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	if strings.Contains(b.String(), "خصم") {
		t.Errorf("a word is in:\n%s", b.String())
	}
	// Only the one it couldn't open is read again.
	if b.Reset(); own.ask(ctx, p, pictureFiles{large.Bytes()}, &b) != nil || sent != 9 || !strings.Contains(b.String(), "read 1 pictures, 7 it had before") {
		t.Errorf("sent %d pictures in all:\n%s", sent, b.String())
	}
	checkWritingSheet(t, st, c.run)
	// It goes on with the same pictures; a run of texts can't take its name.
	calls := today.Calls()
	if err := c.ask(ctx, p, pictureFiles{img.Bytes()}, io.Discard); err != nil || today.Calls() != calls {
		t.Errorf("asked again: %v, %d times", err, today.Calls()-calls)
	}
	texts := c
	texts.pictures, texts.posts = 0, 4
	if err := texts.ask(ctx, p, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "the other kind") {
		t.Errorf("a run of both kinds: %v", err)
	}
	// A model that stops answering is left out for now; the others go on.
	jobs = jobs[:0]
	for i := range 24 {
		jobs = append(jobs, &core.MediaJob{MediaID: fmt.Sprintf("fb:media:more%d", i), OwnerContentID: posts[0].ContentID, Platform: "facebook",
			SourceID: "fb:page:1", Kind: "photo", Bucket: "b", Key: "k", DeleteAfter: time.Now().Add(72 * time.Hour), AckFormat: core.AckFB})
	}
	if _, err := st.InsertMediaJobs(ctx, jobs, "analysis"); err != nil {
		t.Fatal(err)
	}
	more := c
	more.run, more.models = "p2", "own/tires,own/good"
	if err := more.ask(ctx, p, pictureFiles{img.Bytes()}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if n := asked["own/tires json_schema"]; n < 3+5 || n > 3+5+3 {
		t.Errorf("a model that stopped answering was asked %d times", n)
	}
	if n := asked["own/good json_schema"]; n <= 8+3+5+3 {
		t.Errorf("the other model was asked %d times", n)
	}
	// An erased picture leaves the test too.
	if _, err := st.DB.Exec(ctx, `DELETE FROM analysis.media_jobs WHERE media_id = 'fb:media:0'`); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT (SELECT count(*) FROM analysis.model_trial_pictures WHERE media_id = 'fb:media:0')
		+ (SELECT count(*) FROM analysis.model_trial_picture_readings WHERE media_id = 'fb:media:0')`); n != 0 {
		t.Errorf("%d rows of an erased picture", n)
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
		"a/B@none+single:300": "a/B@none+single 300", "a/B+single": "a/B+single 0", "+single": "",
		"today+media": "today+media 0", "today+media:40": "today+media 40", "a/B@none+single+media": "a/B@none+single+media 0",
		"today+media2": "today+media2 0", "today+media9:40": "today+media9 40", "a/B@none+media2": "a/B@none+media2 0", "today+media1": "", "today+media22": "", "today+media2+640": "",
		"today+single+media": "", "today@low+media": "", "+media": "",
		"today+media3": "today+media3 0", "a/B@none+media3": "",
		"today+about": "today+about 0", "today+seen": "today+seen 0", " today+seen ": "today+seen 0", "today+about:40": "today+about 40", "today+about+seen": "", "today+media+about": "",
		"today+about+640": "", "a/B@none+about": "", "a/B+seen": "", "today@low+seen": "", "+seen": "",
		"today+640": "today+640 0", "today+640:100": "today+640 100", "a/B@none+640": "a/B@none+640 0", "today+media+640": "", "today@low+640": "", "today+50": "", "today+9000": "",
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
