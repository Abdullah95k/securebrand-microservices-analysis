package main

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// TestModelsWhole: what posts as a whole are about is asked once more without
// the names, in a request of its own and along with the post's first picture.
func TestModelsWhole(t *testing.T) {
	p, today, tax := trialPipeline(t, "http://127.0.0.1:1")
	st, ctx := p.Store, context.Background()
	seed, err := entities.LoadSeed("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SeedIfEmpty(ctx, seed); err != nil {
		t.Fatal(err)
	}
	names, err := st.LoadRegistry(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p.SetEntities(names)
	p.Cfg.Grouping.PostShortChars = 0
	p.Cfg.Media.PerceiveOnly = true // this trial needs the whole answer all the same
	posts, jobs := trialPosts(8)
	for _, it := range posts {
		it.SourceName = "أخبار الاختبار"
		it.Text = strings.Repeat("خبر طويل من المدينة اليوم. ", 5)
	}
	// The first post has a video, the second's picture is gone, the third has
	// two, the fourth says it has more than the one that came, and the fifth
	// speaks well of a name.
	jobs[0].Kind, jobs[1].Key = "video", "gone"
	second := *jobs[2]
	second.MediaID += "a"
	jobs = append(jobs, &second)
	posts[3].MediaIDs = []string{jobs[3].MediaID, "tt:media:later"}
	posts[4].Text += " شكرا Zain Iraq"
	comment := &core.Item{ContentID: "fb:comment:1", Platform: "facebook", Kind: core.KindComment, SourceID: "fb:page:1", ThreadID: posts[4].ContentID, ParentID: posts[4].ContentID,
		AuthorKey: []byte{9}, CreatedAt: posts[4].CreatedAt, ObservedAt: posts[4].ObservedAt, Text: "شكد سعره", Status: core.StatusVisible, Version: 1}
	if _, err := st.Ingest(ctx, append(posts, comment), p.Plan); err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertMediaJobs(ctx, jobs, "analysis"); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	about, seen, pictures := 0, 0, 0
	today.Fail = func(req provider.Request) error {
		mu.Lock()
		defer mu.Unlock()
		b, _ := json.Marshal(req.Schema)
		schema := string(b)
		switch {
		case strings.Contains(schema, `"post":`):
			seen++
			if len(req.Images) != 1 || !strings.HasPrefix(req.User, "page: أخبار الاختبار\n") || !strings.Contains(req.User, "خبر طويل") || !strings.Contains(req.System, "\n- post: the whole post") {
				t.Errorf("the picture's request about its post: %d pictures, %s", len(req.Images), req.User)
			}
		case len(req.Images) > 0:
			pictures++
			if strings.Contains(req.User, "page:") || strings.Contains(req.System, "\n- post: ") {
				t.Errorf("the picture's request isn't production's: %s", req.User)
			}
		case !strings.Contains(schema, `"ents"`):
			about++
			// It is told what this run read in the picture, and no names.
			if !strings.Contains(req.User, "A phone by Zain Iraq") || strings.Contains(req.User, "hints") || strings.Contains(req.System, "ENTITIES") {
				t.Errorf("the request about the whole posts: %s", req.User)
			}
		}
		return nil
	}
	today.Media = func(req provider.Request) string {
		if b, _ := json.Marshal(req.Schema); !strings.Contains(string(b), `"post":`) {
			return `{"ocr":"خصم كبير جدا اليوم","desc":"A phone by Zain Iraq.","people":3,"sent":"positive","conf":80,"topics":["other"],"flags":[]}`
		}
		return `{"ocr":"خصم كبير","desc":"x","people":3,"sent":"positive","conf":80,"topics":["other"],"flags":[],
			"post":{"sent":"negative","score":-70,"conf":90,"topics":["politics.parliament"],"intent":"complaint","emotion":"anger","flags":[]}}`
	}
	var img bytes.Buffer
	if err := png.Encode(&img, image.NewRGBA(image.Rect(0, 0, 300, 200))); err != nil {
		t.Fatal(err)
	}
	c := modelsAsk{run: "seen-1", models: "today+about,today+seen", provider: "deepinfra", comments: 600, posts: 100, perPost: 5, days: 3, seed: 1, maxUSD: 15}
	var b strings.Builder
	if err := c.ask(ctx, p, pictureFiles{img.Bytes()}, &b); err != nil {
		t.Fatal(err, b.String())
	}
	if os.Getenv("MODELS_SHEET_MEDIA") != "" {
		t.Log(b.String())
	}
	if about == 0 || seen != 4 || pictures != 8 {
		t.Errorf("%d requests about the whole posts, %d with a picture, %d about the pictures alone", about, seen, pictures)
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	for _, want := range []string{
		"4 posts with one picture to ask about; 1 others passed over", "run seen-1: 4 texts", "today+picture 4 4", "today+picture again 4 4",
		"was asked only about the post as a whole", "today+about and today+seen were asked about posts as a whole only",
		// One of the four names somebody, well both times. Where the picture
		// answers for the post its mood turns.
		"posts with a name 1", "the opposite of the mood toward all its names 0.0 / 0.0, 0.0 → 0.0", "the opposite of the mood toward all its names 0.0 / 0.0, 0.0 → 25.0",
		"4 posts of these texts show something that was read",
		"once more with the whole post pictures 4 4 the same mood, of 100 100.0 ± 0.0 100.0 ± 0.0 words of the writing: found again, and how many more 16: 100.0%, +0 16: 50.0%, +0",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	for _, no := range []string{"Zain", "خبر", "خصم", ":post:", ":media:"} {
		if strings.Contains(b.String(), no) {
			t.Errorf("%q is in:\n%s", no, b.String())
		}
	}
	// The page shows the names of the text beside the answers about the whole.
	rs, err := st.TrialReadings(ctx, "seen-1")
	if err != nil {
		t.Fatal(err)
	}
	by := byWay(rs)
	whole := by[trialPass{"today+seen", 1}]
	if len(whole) != 4 {
		t.Errorf("%d posts read along with their picture", len(whole))
	}
	for id, r := range whole {
		first := by[trialPass{"today", 1}][id]
		if r.Sentiment != "negative" || r.Topics[0] != "politics.parliament" || r.Lang != first.Lang || len(r.Entities) != len(first.Entities) {
			t.Errorf("%+v beside %+v", r, first)
		}
	}
	pairs, err := modelPairsOf(ctx, st, "seen-1", []string{"today+seen"}, 120)
	if err != nil || len(pairs.pairs) != 4 {
		t.Fatal("the page's posts", err, len(pairs.pairs))
	}
	b.Reset()
	if n, err := pairs.sheet(ctx, &b, st, tax); err != nil || n != 4 || !strings.Contains(b.String(), "المكتوب: خصم كبير جدا اليوم") {
		t.Errorf("%d posts on the page, %v, or not what the run read in their pictures", n, err)
	}
	// Nothing of it is a result or an acknowledgement.
	var n int
	if err := st.DB.QueryRow(ctx, `SELECT (SELECT count(*) FROM analysis.media_analyses) + (SELECT count(*) FROM analysis.provider_requests)
		+ (SELECT count(*) FROM analysis.outbox) + (SELECT count(*) FROM analysis.media_jobs WHERE tries > 0 OR state <> 'pending')`).Scan(&n); err != nil || n != 0 {
		t.Errorf("the test left %d traces outside its tables, %v", n, err)
	}
	// Asked once more, nothing is asked again, and what is gone by then is
	// only missing.
	before := about + seen + pictures
	if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET key = 'gone'`); err != nil {
		t.Fatal(err)
	}
	b.Reset()
	if err := c.ask(ctx, p, pictureFiles{img.Bytes()}, &b); err != nil || !strings.Contains(b.String(), "0 posts with one picture to ask about; 4 others") || !strings.Contains(b.String(), "the pictures themselves") {
		t.Error(err, b.String())
	}
	if n := about + seen + pictures - before; n != 0 {
		t.Errorf("%d requests twice", n)
	}
	// Not in a run with comments or of posts read already.
	if err := st.SaveTrialTexts(ctx, "context-9", []store.TrialText{{ContentID: comment.ContentID, CreatedAt: comment.CreatedAt, Place: 1, Route: core.RouteComment, Request: 1}}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []modelsAsk{{run: "context-9"}, {run: "x", withMedia: true}} {
		bad.models, bad.provider, bad.posts, bad.perPost, bad.days, bad.maxUSD = "today+seen", "deepinfra", 4, 1, 1, 15
		if err := bad.ask(ctx, p, pictureFiles{}, io.Discard); err == nil {
			t.Errorf("%s is taken", bad.run)
		}
	}
	// Neither is for pictures alone.
	for _, way := range []string{"today+about", "today+seen"} {
		if err := (&modelsAsk{run: "x", models: way, provider: "deepinfra", pictures: 4, perPost: 1, days: 1, maxUSD: 15}).ask(ctx, p, pictureFiles{}, &b); err == nil {
			t.Errorf("%s is taken for pictures", way)
		}
	}
}
