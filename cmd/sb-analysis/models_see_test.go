package main

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"strings"
	"sync"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
)

// today+see asks today's model once more about the same pictures, as with
// media.perceive_only. The report compares what is in them and says that the
// mood, the topics and the advertising weren't asked for.
func TestModelsSee(t *testing.T) {
	p, today, _ := trialPipeline(t, "http://127.0.0.1:1", "own/good")
	var mu sync.Mutex
	asked := map[bool]int{}
	today.Media = func(r provider.Request) string {
		mu.Lock()
		defer mu.Unlock()
		see := !strings.Contains(r.System, "TAXONOMY")
		if asked[see]++; see {
			return `{"ocr":"خصم كبير لفترة","desc":"A shop.","people":2,"logos":[{"name":"Zain","id":"","conf":90}],"ents":[],"flags":["weapons"]}`
		}
		return `{"ocr":"خصم كبير لفترة محدودة","desc":"A shop.","people":2,"sent":"positive","conf":80,"logos":[{"name":"Zain","id":"","conf":90}],"topics":["other"],"flags":["weapons","ad_own","defamation"]}`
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
	if err := png.Encode(&img, image.NewGray(image.Rect(0, 0, 300, 200))); err != nil {
		t.Fatal(err)
	}
	c := modelsAsk{run: "see-1", models: "today+see", provider: "deepinfra", pictures: 100, perPost: 20, days: 3, seed: 1, maxUSD: 15}
	var b strings.Builder
	if err := c.ask(ctx, p, pictureFiles{img.Bytes()}, &b); err != nil {
		t.Fatal(err, b.String())
	}
	if asked[false] != 16 || asked[true] != 8 {
		t.Errorf("asked %v", asked)
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	for _, want := range []string{
		"[2] today's again 8 8", "[3] today+see 8 8", "mood 100.0 ± 0.0 not asked", "people in it, or none 100.0 ± 0.0 100.0 ± 0.0",
		"words of the writing 32: 100.0%, +0 32: 75.0%, +0", "logos 8: 100.0%, +0 8: 100.0%, +0", "topics 8: 100.0%, +0 not asked",
		"ad: own 8: 100.0%, +0 not asked", "legal: defamation 8: 100.0%, +0 not asked", "legal: weapons 8: 100.0%, +0 8: 100.0%, +0",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	if strings.Contains(out, "خصم") {
		t.Errorf("writing is in:\n%s", b.String())
	}
	// It is for pictures, and today's model's alone.
	c.run, c.pictures, c.posts = "see-2", 0, 4
	if err := c.ask(ctx, p, nil, &b); err == nil || !strings.Contains(err.Error(), "--pictures") {
		t.Errorf("texts: %v", err)
	}
	c.run, c.pictures, c.models = "see-3", 100, "own/good+see"
	if err := c.ask(ctx, p, nil, &b); err == nil || !strings.Contains(err.Error(), "today+see") {
		t.Errorf("another model: %v", err)
	}
}
