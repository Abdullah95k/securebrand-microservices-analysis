package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
)

// TestModelsWithMedia: today's model reads texts of posts whose picture or
// video was read, twice as today and once with what the posts show.
// MODELS_SHEET_MEDIA and SB_MARKS_PAGE_MEDIA write the pages to files, to look
// at.
func TestModelsWithMedia(t *testing.T) {
	p, today, tax := trialPipeline(t, "http://127.0.0.1:1")
	st, db, ctx := p.Store, p.Store.DB, context.Background()
	seed, err := entities.LoadSeed("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SeedIfEmpty(ctx, seed); err != nil {
		t.Fatal(err)
	}
	reg, err := st.LoadRegistry(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p.SetEntities(reg)
	// 16 posts, two thirds of them with a picture or video that was read, half
	// with little text; 4 comments on each.
	at := time.Now().Add(-3 * time.Hour)
	var items []*core.Item
	for i := range 16 {
		platform, code := "facebook", "fb"
		if i%2 == 1 {
			platform, code = "tiktok", "tt"
		}
		post := fmt.Sprintf("%s:post:%d", code, 100000000000000+i)
		text := "#وسم قصير"
		if i%4 > 1 {
			text = strings.Repeat("خبر طويل من المدينة اليوم. ", 10)
		}
		items = append(items, &core.Item{ContentID: post, Platform: platform, Kind: core.KindPost, SourceID: code + ":page:1", SourceName: "أخبار الاختبار",
			ThreadID: post, AuthorKey: []byte{1}, CreatedAt: at, ObservedAt: at, Text: text, Status: core.StatusVisible, Version: 1})
		for k := range 4 {
			items = append(items, &core.Item{ContentID: fmt.Sprintf("%s:comment:%d-%d", code, i, k), Platform: platform, Kind: core.KindComment, SourceID: code + ":page:1",
				ThreadID: post, ParentID: post, AuthorKey: []byte{byte(i), byte(k)}, CreatedAt: at, ObservedAt: at, Text: fmt.Sprintf("شكد سعره %d %d", i, k),
				Status: core.StatusVisible, Version: 1})
		}
	}
	p.Cfg.Grouping.PostShortChars = 0
	if _, err := st.Ingest(ctx, items, p.Plan); err != nil {
		t.Fatal(err)
	}
	for _, step := range []func(context.Context) error{p.SubmitBatches, p.PollBatches} {
		if err := step(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(ctx, `INSERT INTO analysis.media_analyses (media_id, owner_content_id, platform, kind, analyzed_at, provider, model, prompt_version,
			taxonomy_version, description, text_in_image, transcript, result)
		SELECT 'm' || content_id, content_id, split_part(content_id, ':', 1), 'video', now(), 'fake', 'm', 'p5', 't1', 'A phone by Zain Iraq <b>.', 'خصم كبير', repeat('هذا الجهاز الجديد ', 80), '{}'
		FROM analysis.content_index WHERE content_id LIKE '%:post:%' AND right(content_id, 2)::int % 3 > 0`); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var with, without []string
	named := map[bool]int{} // requests that ask about each name, by whether of posts
	today.Fail = func(req provider.Request) error {
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(req.System, "PICTURES AND VIDEOS") {
			with = append(with, req.User)
			if schema, _ := json.Marshal(req.Schema); strings.Contains(string(schema), `"named"`) {
				named[strings.Contains(string(schema), `"kw"`)]++
			}
		} else {
			without = append(without, req.User)
		}
		return nil
	}
	c := modelsAsk{run: "context-1", models: "today+media", provider: "deepinfra", comments: 12, posts: 6, withMedia: true, perPost: 2, days: 3, seed: 1, maxUSD: 15}
	var b strings.Builder
	if err := c.ask(ctx, p, nil, &b); err != nil {
		t.Fatal(err, b.String())
	}
	if os.Getenv("MODELS_SHEET_MEDIA") != "" {
		t.Log(b.String())
	}
	if len(with) == 0 || len(without) != 2*len(with) {
		t.Errorf("%d requests with the pictures, %d without", len(with), len(without))
	}
	for _, r := range with {
		if !strings.Contains(r, "A phone by Zain Iraq") || !strings.Contains(r, "هذا الجهاز الجديد") {
			t.Errorf("it isn't told what the post shows: %s", r)
		}
	}
	if s := strings.Join(without, ""); strings.Contains(s, "A phone by") || strings.Contains(s, "shows") {
		t.Error("today's reading is told what the post shows")
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	for _, want := range []string{
		"run context-1: 18 texts in", "(comment 12, facebook 10, post 6, tiktok 8)", "today+media",
		"comments comments, facebook comments, little text comments, more text comments, tiktok posts posts, facebook posts, little text posts, more text posts, tiktok",
		"texts 12 6 6 6 6 6 4 3 3 2", "names on our list, any 0 → 0 0 → 0 0 → 0 0 → 0 0 → 0 0 → 100 0 → 100 0 → 100 0 → 100 0 → 100",
		"posts of these texts show something that was read",
		"a text: first / again → shown 0.00 / 0.00 → 0.00",
		"names the first hasn't: again → shown 0 → 0 0 → 0 0 → 0 0 → 0 0 → 0 0 → 6 0 → 4 0 → 3 0 → 3 0 → 2",
		"only in what is shown or said 0 → 0 0 → 0 0 → 0 0 → 0 0 → 0 0 → 6",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	for _, no := range []string{"Zain", "سعره", "الجهاز", ":post:", ":comment:"} {
		if strings.Contains(b.String(), no) {
			t.Errorf("%q is in:\n%s", no, b.String())
		}
	}
	// Another name for the same way asks anew, beside what the run has.
	asked := len(with)
	c.models = "today+media2"
	b.Reset()
	if err := c.ask(ctx, p, nil, &b); err != nil {
		t.Fatal(err, b.String())
	}
	if len(with) != 2*asked || len(without) != 2*asked || strings.Count(b.String(), "how many of 100 readings change") != 2 {
		t.Errorf("%d requests with the pictures, %d without:\n%s", len(with), len(without), b.String())
	}
	if pairs, err := modelPairsOf(ctx, st, "context-1", []string{"today+media2"}, 120); err != nil || len(pairs.pairs) != 6 {
		t.Error(err, len(pairs.pairs))
	}
	if len(named) != 0 {
		t.Errorf("asked about each name: %v", named)
	}
	// +media3 asks about each name in a post's text on its own line. Here every
	// post names one: of the first the answer says it isn't about it, of the
	// second nothing.
	if _, err := db.Exec(ctx, `UPDATE analysis.content_items SET text = text || ' Zain Iraq' WHERE kind = 'post'`); err != nil {
		t.Fatal(err)
	}
	lines := 0
	today.Named = func(string) (about, ok bool) {
		mu.Lock()
		defer mu.Unlock()
		lines++
		return lines > 2, lines != 2
	}
	c.models = "today+media3"
	b.Reset()
	if err := c.ask(ctx, p, nil, &b); err != nil {
		t.Fatal(err, b.String())
	}
	out = strings.Join(strings.Fields(b.String()), " ")
	if named[true] == 0 || named[false] != 0 || lines != 6 || strings.Count(out, "answered that the post isn't about it") != 1 {
		t.Errorf("asked about each name: %v, %d lines:\n%s", named, lines, b.String())
	}
	for _, want := range []string{"not given: answered that the post isn't about it / no answer 0 / 0 0 / 0 0 / 0 0 / 0 0 / 0 1 / 1", "given by both without the pictures 0 0 0 0 0 0"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	today.Named = nil
	// A picture has no picture beside it, and nobody asks for today's twice.
	for _, bad := range []modelsAsk{{run: "x", models: "today+media", pictures: 4}, {run: "x", models: "today"}, {run: "x", models: "today+single+media"}} {
		bad.provider, bad.perPost, bad.days, bad.maxUSD = "deepinfra", 1, 1, 15
		if err := bad.ask(ctx, p, nil, io.Discard); err == nil {
			t.Errorf("%+v is taken", bad)
		}
	}

	pairs, err := modelPairsOf(ctx, st, "context-1", []string{"today+media"}, 120)
	if err != nil || len(pairs.pairs) != 6 {
		t.Fatal(err, len(pairs.pairs))
	}
	b.Reset()
	if n, err := pairs.sheet(ctx, &b, st, tax); err != nil || n != 6 {
		t.Fatal(n, err)
	}
	page := regexp.MustCompile(`sha256-[^"]+`).ReplaceAllString(b.String(), "")
	for _, want := range []string{"A phone by Zain Iraq &lt;b&gt;.", "المكتوب: خصم كبير", "الكلام: هذا الجهاز الجديد", `data-shows="video"`, "https://www.tiktok.com/"} {
		if !strings.Contains(page, want) {
			t.Errorf("the page has no %q", want)
		}
	}
	for _, no := range []string{"today", "+media", "context-1"} {
		if strings.Contains(page, no) {
			t.Errorf("the page holds %q", no)
		}
	}
	// The marks are counted apart for posts and comments with little and with
	// more text: here the posts with little text gain, the others lose.
	line := pairs.code
	for _, x := range pairs.pairs {
		it := items[slices.IndexFunc(items, func(it *core.Item) bool { return it.ContentID == x.text.ContentID })]
		better, other := "B", "A"
		if x.otherFirst {
			better, other = other, better
		}
		if strings.HasPrefix(it.Text, "خبر") {
			better = other
		}
		line += fmt.Sprint(" ", x.text.Place, better)
	}
	b.Reset()
	if err := pairs.score(ctx, &b, st, line); err != nil {
		t.Fatal(err)
	}
	out = strings.Join(strings.Fields(b.String()), " ")
	for _, want := range []string{"6 of 6 texts marked 3 better, 3 today's better", "posts 6 3 3 0 0 no", "posts, little text 3 3 0 0 0 no", "posts, more text 3 0 3 0 0 no"} {
		if !strings.Contains(out, want) {
			t.Errorf("the score has no %q:\n%s", want, b.String())
		}
	}
	if path := os.Getenv("MODELS_SHEET_MEDIA"); path != "" {
		_ = os.WriteFile(path, []byte(b.String()), 0o600)
	}

	// The marks page shows it under the post, too.
	b.Reset()
	if err := (marksSheet{run: "measure-9", texts: 16, twice: 2, days: 3, perPost: 2, perRequest: 5, seed: 1}).sheet(ctx, st, &b, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"The video, as a program read it", "A phone by Zain Iraq &lt;b&gt;.", "<b>Written in it:</b> خصم كبير", "<b>Said in it:</b> هذا"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("the marks page has no %q", want)
		}
	}
	if path := os.Getenv("SB_MARKS_PAGE_MEDIA"); path != "" {
		_ = os.WriteFile(path, []byte(b.String()), 0o600)
	}
}
