package main

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
)

// TestModelsWithSpeech: a run drawn by speech holds only texts of posts with a
// video in which enough is said, each platform in its own share, and none of a
// post that a run had before. Its page can leave out what a program found in
// the post.
func TestModelsWithSpeech(t *testing.T) {
	p, _, tax := trialPipeline(t, "http://127.0.0.1:1")
	st, db, ctx := p.Store, p.Store.DB, context.Background()
	p.SetEntities(entities.New([]entities.Entity{{ID: "zain", Name: "Zain Iraq", Type: "brand"}}, []entities.Alias{{EntityID: "zain", Alias: "زين العراق"}}, nil))
	// 40 posts, every fourth on Facebook, and two comments on each. By their
	// last figure: 0 to 4 with speech, 5 with captions, 6 a few words, 7 a
	// picture, 8 and 9 nothing.
	at := time.Now().Add(-3 * time.Hour)
	var items []*core.Item
	for i := range 40 {
		platform, code := "tiktok", "tt"
		if i%4 == 0 {
			platform, code = "facebook", "fb"
		}
		post := fmt.Sprintf("%s:post:%d", code, 100000000000000+i)
		it := &core.Item{ContentID: post, Platform: platform, Kind: core.KindPost, SourceID: code + ":page:1", SourceName: "أخبار الاختبار",
			ThreadID: post, AuthorKey: []byte{1}, CreatedAt: at, ObservedAt: at, Text: fmt.Sprintf("خبر اليوم %d", i), Status: core.StatusVisible, Version: 1}
		if i%10 == 5 {
			it.Captions = strings.Repeat("كلام ", 12) + "انتهى"
		}
		items = append(items, it)
		for k := range 2 {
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
			taxonomy_version, description, transcript, result)
		SELECT 'm' || content_id, content_id, split_part(content_id, ':', 1), CASE WHEN n = 7 THEN 'image' ELSE 'video' END, now(), 'fake', 'm', 'p5', 't1', 'A phone by Zain Iraq.',
			CASE WHEN n < 5 THEN repeat('هذا الجهاز ', 8) WHEN n = 6 THEN 'كلمة' END, '{}'
		FROM (SELECT content_id, right(content_id, 1)::int AS n FROM analysis.content_index WHERE content_id LIKE '%:post:%') c WHERE n < 8 AND n <> 5`); err != nil {
		t.Fatal(err)
	}
	c := modelsAsk{run: "speech-1", models: "today+media", provider: "deepinfra", comments: 20, posts: 6, speech: 60, perPost: 1, days: 3, seed: 1, maxUSD: 15}
	if err := c.ask(ctx, p, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	// What a run holds: its texts, how many of them on Facebook, and how many
	// are of posts in whose video too little is said.
	holds := func(run string) (got string) {
		t.Helper()
		if err := db.QueryRow(ctx, `SELECT concat_ws(' ', count(*) FILTER (WHERE route = 'comment'), count(*) FILTER (WHERE route = 'post'), count(*) FILTER (WHERE content_id LIKE 'fb:%'),
				count(*) FILTER (WHERE (regexp_match(content_id, '(\d)(-\d)?$'))[1]::int > 5), count(DISTINCT regexp_replace(content_id, '^.*[:](1000000000000)?0*(\d+)(-\d)?$', '\2')))
			FROM analysis.model_trial_texts WHERE run = $1`, run).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	// 24 posts qualify, 6 of them on Facebook.
	if got := holds("speech-1"); !regexp.MustCompile(`^20 6 [5-9] 0 2\d$`).MatchString(got) {
		t.Errorf("comments, posts, on Facebook, with too little speech, different posts: %s", got)
	}
	// What is left for the next run are the posts of none of them.
	var left int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM generate_series(0, 39) i WHERE i % 10 <= 5 AND NOT EXISTS (SELECT 1 FROM analysis.model_trial_texts
		WHERE content_id LIKE '%:comment:' || i || '-%' OR content_id LIKE '%:post:' || 100000000000000 + i)`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	c.run, c.comments, c.posts, c.models = "speech-2", 0, 20, "today+about"
	err := c.ask(ctx, p, nil, io.Discard)
	if left == 0 && err == nil || left > 0 && (err != nil || !strings.HasPrefix(holds("speech-2"), fmt.Sprintf("0 %d ", left))) {
		t.Errorf("the second run, with %d posts left: %s, %v", left, holds("speech-2"), err)
	}

	pairs, err := modelPairsOf(ctx, st, "speech-1", []string{"today+media"}, 60, "speech")
	if err != nil {
		t.Fatal(err)
	}
	for _, hide := range []bool{false, true} {
		var b strings.Builder
		pairs.hideShown = hide
		if _, err := pairs.sheet(ctx, &b, st, tax); err != nil {
			t.Fatal(err)
		}
		for _, x := range []string{"A phone by", "هذا الجهاز", "data-shows", "وتحته ما وجده"} {
			if strings.Contains(b.String(), x) == hide {
				t.Errorf("hidden %v: %q on the page: %v", hide, x, !hide)
			}
		}
		if strings.Contains(b.String(), "واسمع ما يُقال فيه") != hide || !strings.Contains(b.String(), "افتح المنشور</a>") {
			t.Errorf("hidden %v: the page doesn't say what to do", hide)
		}
	}

	for _, bad := range []modelsAsk{{run: "x", speech: 60, withMedia: true}, {run: "x", speech: -1}, {run: "x", speech: 60, pictures: 4}} {
		bad.models, bad.provider, bad.comments, bad.perPost, bad.days, bad.maxUSD = "today+media", "deepinfra", 4, 1, 1, 15
		if bad.pictures > 0 {
			bad.models = "today+640"
		}
		if err := bad.ask(ctx, p, nil, io.Discard); err == nil {
			t.Errorf("%+v is taken", bad)
		}
	}
}
