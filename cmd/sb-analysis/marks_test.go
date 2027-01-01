package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/marks"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
)

// TestMarks: a page of comments for a person, its lines kept, the same
// comments read by other models, and every reading measured against the
// person. SB_MARKS_PAGE writes the page to a file, to look at.
func TestMarks(t *testing.T) {
	models := &openModels{t: t, seen: map[string][]map[string]any{}}
	srv := httptest.NewServer(models)
	defer srv.Close()
	p, _, _ := trialPipeline(t, srv.URL, "own/good")
	st, db, ctx := p.Store, p.Store.DB, context.Background()
	at := time.Now().Add(-3 * time.Hour)
	texts := []string{"شكرا رجعت الكهرباء عدنا بالمنطقة", "خوش خدمة 😂", "شوكت يفتح المحل؟", "التطبيق زين بس بطيء هواي", "عاشت ايدكم", `<script>alert(1)</script> شنو هذا الكلام الفارغ`}
	var items []*core.Item
	for i := range 64 {
		pl := trialPlatforms[i%4]
		post := fmt.Sprintf("%s:post:%d", pl.code, 100000000000000+i%16)
		it := &core.Item{ContentID: fmt.Sprintf("%s:comment:%d", pl.code, i), Platform: pl.name, Kind: core.KindComment, SourceID: pl.code + ":page:1", ThreadID: post,
			ParentID: post, AuthorKey: []byte{byte(i)}, CreatedAt: at, ObservedAt: at, Text: fmt.Sprint(texts[i/4%len(texts)], " ", i), Status: core.StatusVisible, Version: 1}
		if i >= 48 { // the posts
			it.Kind, it.ContentID, it.ParentID, it.SourceName = core.KindPost, post, "", "أخبار الاختبار"
			it.Text = strings.Repeat("خبر عن خدمات المدينة اليوم. ", 1+i)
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
	c := marksSheet{run: "measure-1", texts: 32, twice: 4, days: 3, perPost: 3, perRequest: 5, seed: 1}
	var page, again, log bytes.Buffer
	if err := c.sheet(ctx, st, &page, &log); err != nil {
		t.Fatal(err)
	}
	if f := os.Getenv("SB_MARKS_PAGE"); f != "" {
		if err := os.WriteFile(f, page.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	html := page.String()
	for _, want := range []string{`data-key="measure-1:32&#43;4"`, "أخبار الاختبار", "خوش خدمة 😂", "&lt;script&gt;alert(1)&lt;/script&gt;", "TikTok", "خبر عن خدمات المدينة اليوم."} {
		if !strings.Contains(html, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	for _, never := range []string{"<script>alert", `"positive"`, `"negative"`, `"plain"`, marks.DrawnJoking, ":comment:"} {
		if strings.Contains(html, never) {
			t.Errorf("the page has %q", never)
		}
	}
	if n := strings.Count(html, `data-kind="a"`); n != 36 {
		t.Errorf("%d cards", n)
	}
	if got := log.String(); !strings.Contains(got, "36 cards in 1 parts: 32 comments (") || !strings.Contains(got, "4 of them twice") || strings.Contains(got, "خوش") {
		t.Error(got)
	}
	if err := c.sheet(ctx, st, &again, &log); err != nil || again.String() != html {
		t.Errorf("another page the second time: %v", err)
	}

	// The person calls every comment negative, but the first positive the
	// second time, and can't tell one.
	cards := marks.Cards(32, 4)
	line := "measure-1:32+4"
	for i, k := range cards {
		m := fmt.Sprint(i+1, "n")
		switch {
		case k.Again && k.Place == firstAgain(cards):
			m = fmt.Sprint(i+1, "p")
		case i == 31:
			m = fmt.Sprint(i+1, "u")
		case i < 4:
			m += "si"
		}
		if i == 20 {
			line += " measure-1:32+4" // two lines sent together
		}
		line += " " + m
	}
	var b bytes.Buffer
	if err := marksSave(ctx, &b, st, line); err != nil || b.String() != "36 marks kept; 36 of 36 in all\n" {
		t.Fatal(err, b.String())
	}
	for _, bad := range []string{"", "measure-1:32+4", "1n 2n", "measure-1:32 1n", "other:32+4 1n", "measure-1:32+4 37n", "measure-1:32+4 1z"} {
		if err := marksSave(ctx, &b, st, bad); err == nil {
			t.Errorf("%q is kept", bad)
		}
	}

	ask := modelsAsk{run: "measure-1", models: "own/good@none", provider: "deepinfra", comments: 600, posts: 400, perPost: 20, days: 3, seed: 1, maxUSD: 15, temperature: 0.2}
	if err := ask.ask(ctx, p, nil, &b); err != nil {
		t.Fatal(err)
	}
	// 8 comments of each platform, at most 5 in a request.
	if n := len(models.seen["own/good"]); n != 8 {
		t.Errorf("%d requests", n)
	}
	if req := fmt.Sprint(models.seen["own/good"][0]["messages"]); !strings.Contains(req, "several") {
		t.Error("the model isn't told that the comments are of several posts")
	}
	// Our own small model, which answers once it has learnt: every mood
	// positive, and nothing about insults.
	health, asked := 0, 0
	own := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			if health++; health == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
			return
		}
		var in struct{ Texts, Posts []string }
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || len(in.Texts) != 32 || health < 2 {
			t.Errorf("asked about %d texts after %d looks: %v", len(in.Texts), health, err)
		}
		if asked++; asked%2 == 1 && in.Posts != nil || asked%2 == 0 && (len(in.Posts) != 32 || slices.Contains(in.Posts, "")) {
			t.Errorf("request %d comes with %d posts: %.60q", asked, len(in.Posts), in.Posts)
		}
		one := `{"sentiment":{"label":"positive","score":0.9}}`
		_, _ = fmt.Fprintf(w, `{"items":[%s]}`, strings.Repeat(one+",", len(in.Texts)-1)+one)
	}))
	defer own.Close()
	b.Reset()
	small := marksClassify{run: "measure-1", url: own.URL, name: "small-model", wait: time.Minute, posts: true}
	for range 2 { // a second time replaces the first
		if err := small.ask(ctx, st, &b); err != nil || !strings.Contains(b.String(), "small-model read 32 comments of measure-1 in ") || strings.Count(b.String(), "(positive 32); it says: sentiment.")%2 != 0 ||
			!strings.Contains(b.String(), "small-model-post read 32 comments of measure-1 in ") {
			t.Fatal(err, b.String())
		}
	}
	for _, bad := range []marksClassify{{run: "other", url: own.URL, name: "small-model"}, {run: "measure-1", url: own.URL, name: pipeline.TrialToday}, {run: "measure-1", url: "http://127.0.0.1:1", name: "x"}} {
		if err := bad.ask(ctx, st, &b); err == nil {
			t.Errorf("%+v is read", bad)
		}
	}
	b.Reset()
	if err := marksReport(ctx, &b, st, "measure-1"); err != nil {
		t.Fatal(err)
	}
	out := regexp.MustCompile(` +`).ReplaceAllString(b.String(), " ")
	for _, want := range []string{
		"run measure-1: 32 of 32 comments marked (negative 31, unclear 1)\n",
		"the same mood the second time in 3 of 4 comments: of 100, 75 (30-95).",
		"own/good@none 31 100 (",
		"today's model, as stored 31 ", "today's model, asked again (2) 31 ",
		"today's model, asked again (1) +0.0 ± 0.0, can't tell which is better ",
		"own/good@none 4: 0, +0 4: 0, +0",
		"small-model 31 0 (", "small-model - - - - ", "small-model-post 31 0 (",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	for _, no := range []string{"خوش", "الكهرباء", ":comment:"} {
		if strings.Contains(b.String(), no) {
			t.Errorf("%q is in:\n%s", no, b.String())
		}
	}
	// Without the later questions nothing is said about them.
	if strings.Contains(out, "calls nameless") || !strings.Contains(out, "own/good@none 4: 0, +0 4: 0, +0 - - ") {
		t.Errorf("hate, sarcasm or names, which nobody was asked:\n%s", b.String())
	}
	// The same cards once more with hate, sarcasm and names: comment 1 is
	// hateful and names someone, 2 is sarcastic and names nobody, and so on,
	// but for the last one, whose name is left open. The second time the
	// person sees names everywhere.
	line = "measure-1:32+4"
	var naming, nameless []int // places: the last cards aren't in their order
	for i, k := range cards {
		m := fmt.Sprint(i+1, "n")
		switch {
		case k.Again:
			m += "m"
		case len(naming)+len(nameless) == 31:
			m += "r"
		case i%2 == 0:
			m += "hm"
			naming = append(naming, k.Place)
		default:
			m += "rk"
			nameless = append(nameless, k.Place)
		}
		line += " " + m
	}
	if err := marksSave(ctx, &b, st, line); err != nil {
		t.Fatal(err)
	}
	// Our list has a clear name for some of them and a doubtful one for
	// others; what the service had read in comment 1 is a private person.
	if _, err := db.Exec(ctx, `INSERT INTO analysis.entities (entity_id, name, type) VALUES ('power', 'Power', 'organization'), ('shop', 'Shop', 'brand')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO analysis.entity_aliases (alias, alias_norm, entity_id, ambiguous, source)
		VALUES ('الكهرباء', 'الكهرباء', 'power', false, 'seed'), ('المحل', 'المحل', 'shop', true, 'seed')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `UPDATE analysis.model_trial_readings r SET result = jsonb_set(r.result, '{private_person_mentions}', '1')
		FROM analysis.model_trial_texts x WHERE x.run = r.run AND x.content_id = r.content_id AND x.place = 1 AND r.way = 'stored'`); err != nil {
		t.Fatal(err)
	}
	var clearMissed, allMissed, clearWrong, allWrong int
	if err := db.QueryRow(ctx, `SELECT count(*) FILTER (WHERE named AND NOT clear), count(*) FILTER (WHERE named AND NOT clear AND NOT doubtful),
			count(*) FILTER (WHERE NOT named AND clear), count(*) FILTER (WHERE NOT named AND (clear OR doubtful))
		FROM (SELECT x.place = ANY($1) AS named, c.text LIKE '%الكهرباء%' AS clear, c.text LIKE '%المحل%' AS doubtful FROM analysis.model_trial_texts x
			JOIN analysis.content_items c USING (content_id) WHERE x.run = 'measure-1' AND x.place = ANY($2)) y`, naming, slices.Concat(naming, nameless)).
		Scan(&clearMissed, &allMissed, &clearWrong, &allWrong); err != nil {
		t.Fatal(err)
	}
	if clearMissed == len(naming) || allMissed == clearMissed || allWrong == clearWrong {
		t.Fatalf("the texts show nothing: %d, %d, %d, %d", clearMissed, allMissed, clearWrong, allWrong)
	}
	b.Reset()
	if err := marksReport(ctx, &b, st, "measure-1"); err != nil {
		t.Fatal(err)
	}
	out = regexp.MustCompile(` +`).ReplaceAllString(b.String(), " ")
	for _, want := range []string{
		fmt.Sprintf("own/good@none 0: 0, +0 %d: 0, +0 %[1]d: 0, +0 %d: 0, +0 ", len(naming), len(nameless)+1), "small-model - - - - ",
		fmt.Sprintf("names: the person sees one in %d comments and none in %d; the second time the same in ", len(naming), len(nameless)),
		fmt.Sprintf("today's model, as stored %d of %d ", len(naming)-1, len(naming)), fmt.Sprintf("own/good@none %d of %[1]d 100 (", len(naming)),
		fmt.Sprintf(" 1 0 of %d \nour list of names, the clear ones %d of %d ", len(nameless), clearMissed, len(naming)),
		fmt.Sprintf(" %d of %d \nour list of names, all %d of %d ", clearWrong, len(nameless), allMissed, len(naming)), fmt.Sprintf(" %d of %d \n", allWrong, len(nameless)),
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	// An erased comment takes its marks along; the other cards keep their
	// numbers.
	var id string
	if err := db.QueryRow(ctx, `SELECT content_id FROM analysis.model_trial_texts WHERE run = 'measure-1' AND place = 1`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `DELETE FROM analysis.model_trial_texts WHERE content_id = $1`, id); err != nil {
		t.Fatal(err)
	}
	again.Reset()
	if err := c.sheet(ctx, st, &again, &log); err != nil || strings.Contains(again.String(), `data-n="1"`) || !strings.Contains(again.String(), `data-n="36"`) {
		t.Errorf("the page after an erasure: %v", err)
	}
	b.Reset()
	if err := marksSave(ctx, &b, st, "measure-1:32+4 1p 2p"); err != nil || !strings.Contains(b.String(), "1 marks kept; ") || !strings.Contains(b.String(), "1 left out") {
		t.Error(err, b.String())
	}
	if err := marksReport(ctx, &b, st, "other"); err == nil {
		t.Error("a report of nothing")
	}
	if err := marksCmd([]string{"other"}); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Error(err)
	}
}

// firstAgain is the comment that comes again first.
func firstAgain(cards []marks.Card) int {
	for _, k := range cards {
		if k.Again {
			return k.Place
		}
	}
	return 0
}
