package main

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"image/png"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
)

// Today's model also gets the pictures in which it found writing as small as a
// platform may give them, and the report says what was lost, beside what it
// doesn't find again in the same picture. None was read before the run: the
// file of one that was is gone.
func TestModelsWidth(t *testing.T) {
	p, today, _ := trialPipeline(t, "http://127.0.0.1:1", "own/good")
	var mu sync.Mutex
	asked := map[image.Point]int{}
	number := regexp.MustCompile(`افتتاح جسر رقم (\d)`)
	today.Media = func(r provider.Request) string {
		c, err := jpeg.DecodeConfig(bytes.NewReader(r.Images[0].Data))
		if err != nil {
			t.Error(err)
		}
		mu.Lock()
		defer mu.Unlock()
		asked[image.Pt(c.Width, c.Height)]++
		n := number.FindStringSubmatch(r.User)
		if n == nil {
			t.Errorf("asked %.300s", r.User)
			return ""
		}
		if c.Width == 640 {
			if asked[image.Pt(819, 1024)] < 8 {
				t.Error("asked for a smaller picture before all were read once")
			}
			if n[1] > "4" {
				t.Errorf("picture %s has no writing in it", n[1])
			}
			return `{"ocr":"خصم كبير لفترة محدودة","desc":"لافتة متجر","people":0,"sent":"neutral","conf":80,"topics":[],"flags":[]}`
		}
		if n[1] > "4" { // one word, or none
			return `{"ocr":"` + map[string]string{"5": "خصم"}[n[1]] + `","desc":"منظر","people":0,"sent":"neutral","conf":80,"topics":["other"],"flags":[]}`
		}
		return `{"ocr":"خصم كبير لفترة محدودة 50 off","desc":"لافتة متجر ملابس","people":0,"sent":"positive","conf":80,"topics":["other"],"flags":[]}`
	}
	st, ctx := p.Store, context.Background()
	posts, jobs := trialPosts(8)
	if _, err := st.Ingest(ctx, posts, p.Plan); err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertMediaJobs(ctx, jobs, "analysis"); err != nil {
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
		"today+640: 8 of the 8 pictures are wider otherwise, and in 5 of these today's model found writing the first time; it was asked about 4",
		"the 4 pictures with writing in them that today+640 read, at most 640 pixels wide",
		"writing: all words 24: 100.0%, +0 24: 66.7%, +0", "writing: Arabic words 16: 100.0%, +0 16: 100.0%, +0",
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
	if strings.Contains(b.String(), "nothing to read") {
		t.Errorf("nothing to read:\n%s", b.String())
	}
	// Another run draws from one platform only; its pictures are as wide as
	// they are sent, so nobody gets them smaller, and the log says so.
	img.Reset()
	if err := png.Encode(&img, image.NewGray(image.Rect(0, 0, 600, 500))); err != nil {
		t.Fatal(err)
	}
	b.Reset()
	c.run, c.platforms = "w3", "tiktok"
	if err := c.ask(ctx, p, pictureFiles{img.Bytes()}, &b); err != nil {
		t.Fatal(err, b.String())
	}
	for _, want := range []string{"run w3: 4 pictures (tiktok 4)", "today+640: 0 of the 4 pictures are wider otherwise", "today+640 was asked for and had nothing to read"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	c.platforms = "myspace"
	if err := c.ask(ctx, p, nil, &b); err == nil || !strings.Contains(err.Error(), "myspace") {
		t.Errorf("an unknown platform: %v", err)
	}
	// A width and a platform are for pictures.
	c.run, c.pictures, c.posts, c.platforms = "w2", 0, 4, ""
	if err := c.ask(ctx, p, nil, &b); err == nil || !strings.Contains(err.Error(), "--pictures") {
		t.Errorf("texts of a width: %v", err)
	}
	c.models, c.platforms = "own/good", "tiktok"
	if err := c.ask(ctx, p, nil, &b); err == nil || !strings.Contains(err.Error(), "--platforms") {
		t.Errorf("texts of a platform: %v", err)
	}
}
