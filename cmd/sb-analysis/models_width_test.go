package main

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"image/png"
	"strings"
	"sync"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
)

// Today's model also gets the pictures with writing in them as small as a
// platform may give them, and the report says what was lost, beside what it
// doesn't find again in the same picture.
func TestModelsWidth(t *testing.T) {
	p, today, _ := trialPipeline(t, "http://127.0.0.1:1", "own/good")
	var mu sync.Mutex
	asked := map[image.Point]int{}
	today.Media = func(r provider.Request) string {
		c, err := jpeg.DecodeConfig(bytes.NewReader(r.Images[0].Data))
		if err != nil {
			t.Error(err)
		}
		mu.Lock()
		defer mu.Unlock()
		asked[image.Pt(c.Width, c.Height)]++
		if c.Width == 640 {
			return `{"ocr":"خصم كبير","desc":"لافتة متجر","people":0,"sent":"neutral","conf":80,"topics":[],"flags":[]}`
		}
		return `{"ocr":"خصم كبير 50 off","desc":"لافتة متجر ملابس","people":0,"sent":"positive","conf":80,"topics":["other"],"flags":[]}`
	}
	st, ctx := p.Store, context.Background()
	posts, jobs := trialPosts(8)
	if _, err := st.Ingest(ctx, posts, p.Plan); err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertMediaJobs(ctx, jobs, "analysis"); err != nil {
		t.Fatal(err)
	}
	// Five have writing in them, one only a word, and two weren't read yet.
	if _, err := st.DB.Exec(ctx, `INSERT INTO analysis.media_analyses (media_id, owner_content_id, platform, kind, analyzed_at, provider, model, prompt_version,
			taxonomy_version, text_in_image, result)
		SELECT media_id, owner_content_id, platform, kind, now(), 'fake', 'm', 'p5', 't1', CASE WHEN media_id = 'tt:media:5' THEN 'خصم' ELSE repeat('خصم كبير ', 4) END, '{}'
		FROM analysis.media_jobs WHERE right(media_id, 1) < '6'`); err != nil {
		t.Fatal(err)
	}
	var img bytes.Buffer
	if err := png.Encode(&img, image.NewGray(image.Rect(0, 0, 1080, 1350))); err != nil {
		t.Fatal(err)
	}
	c := modelsAsk{run: "w1", models: "today+640:4", provider: "deepinfra", pictures: 100, perPost: 20, days: 3, seed: 1, maxUSD: 15}
	var b strings.Builder
	if err := c.ask(ctx, p, pictureFiles{img.Bytes()}, &b); err != nil {
		t.Fatal(err, b.String())
	}
	if asked[image.Pt(819, 1024)] != 16 || asked[image.Pt(640, 800)] != 4 || len(asked) != 2 {
		t.Errorf("asked %v", asked)
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	for _, want := range []string{
		"[2] today's again 8 8", "[3] today+640 4 4",
		"the 4 pictures with writing in them that today+640 read, at most 640 pixels wide",
		"writing: all words 16: 100.0%, +0 16: 50.0%, +0", "writing: Arabic words 8: 100.0%, +0 8: 100.0%, +0",
		"writing: numbers 4: 100.0%, +0 4: 0.0%, +0", "writing: none at all now 0 0", "description: its words 12: 100.0%, +0 12: 66.7%, +0",
		"topics 4: 100.0%, +0 4: 0.0%, +0", "the same mood 100.0% 0.0%", "people in it, or none 100.0% 100.0%",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	for _, no := range []string{"خصم", "متجر", ":media:"} {
		if strings.Contains(b.String(), no) {
			t.Errorf("%q is in:\n%s", no, b.String())
		}
	}
	// The same run goes on with the same ones.
	calls := today.Calls()
	if err := c.ask(ctx, p, pictureFiles{img.Bytes()}, &b); err != nil || today.Calls() != calls {
		t.Errorf("asked again: %v, %d times", err, today.Calls()-calls)
	}
	// A width is for pictures.
	c.run, c.pictures, c.posts = "w2", 0, 4
	if err := c.ask(ctx, p, nil, &b); err == nil || !strings.Contains(err.Error(), "--pictures") {
		t.Errorf("texts of a width: %v", err)
	}
}
