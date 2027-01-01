package media_test

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/media"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
)

// TestCoverTrial: the comparison asks about a post's cover and video apart and
// together, twice each, for the posts where both wait. It leaves the files in
// the queue, and keeps nothing but what it paid.
func TestCoverTrial(t *testing.T) {
	ctx := context.Background()
	e := newCoverEnv(t, nil)
	e.add(t, "new.cover", "new.video", "old.cover", "old.video")
	e.add(t, "alone.cover") // no video: not drawn
	e.fp.Media = func(r provider.Request) string {
		names := []map[string]any{{"name": "On the cover", "type": "brand", "sent": "neutral"}}
		topics := []string{"other"}
		if len(r.Images) > 1 {
			names[0]["name"] = "In the video"
			if strings.Contains(r.User, prompt.CoverToo) {
				names = append(names, map[string]any{"name": "On the cover", "type": "brand", "sent": "neutral"})
			}
		}
		b, _ := json.Marshal(map[string]any{"ocr": "نص", "desc": "x", "sent": "neutral", "conf": 80, "topics": topics, "ents": names})
		return string(b)
	}
	trial := &media.CoverTrial{W: e.w, Posts: 5, Seed: 1, MaxUSD: 1}
	posts, ways, gone, err := trial.Run(ctx)
	if err != nil || len(posts) != 2 || gone != 0 {
		t.Fatalf("%d posts, %d gone, %v", len(posts), gone, err)
	}
	for i, name := range []string{"cover alone", "video alone", "both in one"} {
		if w := ways[i]; w.Name != name || w.Requests != 4 || w.Failed != 0 || w.Usage.OutputTokens == 0 {
			t.Errorf("%+v, want 4 requests of %q", w, name)
		}
	}
	kinds, read := media.CoverCounts(posts)
	names := kinds[1]
	if read != 2 || names.Today != 2 || names.Together != 2 || names.CoverPosts != 100 || names.Only.Of != 4 || names.Only.Kept != 1 || names.Sure.Of != 2 || names.Sure.Kept != 1 {
		t.Errorf("%d posts, names: %+v", read, names)
	}
	if topics := kinds[2]; topics.Name != "topics" || topics.Today != 1 || topics.Only.Of != 0 || topics.All.Lost() {
		t.Errorf("topics: %+v", topics)
	}
	if today, together := media.CoverText(posts); today != 4 || together != 2 {
		t.Errorf("%.0f and %.0f characters of text, want 4 and 2", today, together)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.media_jobs WHERE state = 'pending' AND lease_until IS NULL AND tries = 0`); n != 5 {
		t.Errorf("%d files wait as before, want all 5", n)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.media_analyses`); n != 0 {
		t.Errorf("%d results stored, want none", n)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.provider_requests WHERE status = 'done' AND route = '`+pipeline.RouteCompare+`'`); n != 12 {
		t.Errorf("%d requests on the day's bill, want 12", n)
	}

	// A file that went meanwhile: its post is passed over, another takes its place.
	delete(e.objs.objects, "b/new.cover")
	if posts, _, gone, err := (&media.CoverTrial{W: e.w, Posts: 1, Seed: 1, MaxUSD: 1}).Run(ctx); err != nil || len(posts) != 1 || gone > 1 {
		t.Errorf("%d posts, %d gone, %v", len(posts), gone, err)
	}
	// No money left: what was read so far comes with the error.
	if _, _, _, err := (&media.CoverTrial{W: e.w, Posts: 5, Seed: 1}).Run(ctx); err == nil || !strings.Contains(err.Error(), "its limit is $0.00") {
		t.Errorf("a trial without money: %v", err)
	}
}

// TestCoverCounts: what one request about both keeps is measured against what
// another reading of today's way gives again.
func TestCoverCounts(t *testing.T) {
	r := func(topics ...string) *core.MediaResult { return &core.MediaResult{Topics: topics} }
	two := func(a, b *core.MediaResult) [2]*core.MediaResult { return [2]*core.MediaResult{a, b} }
	var posts []media.CoverReading
	for range 20 {
		posts = append(posts,
			// The cover's topic is there every time, and lost in one request.
			media.CoverReading{two(r("c"), r("c")), two(r("v"), r("v")), two(r("v"), r("v"))},
			// The cover's topic was a guess: another reading doesn't give it either.
			media.CoverReading{two(r("x"), r("v")), two(r("v"), r("v")), two(r("v"), r("v"))})
	}
	posts = append(posts, media.CoverReading{two(r("c"), nil), two(r("v"), r("v")), two(r("v"), r("v"))}) // an answer missing
	kinds, read := media.CoverCounts(posts)
	k := kinds[2]
	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-9 }
	if read != 40 || !near(k.Today, 1.75) || !near(k.Together, 1) || !near(k.CoverPosts, 75) {
		t.Fatalf("%d posts: %+v", read, k)
	}
	// 60 of the cover's alone: 40 sure ones found again, 20 guesses not.
	if k.Only.Of != 60 || !near(k.Only.Again, 2.0/3) || k.Only.Kept != 0 || !k.Only.Lost() || !k.All.Lost() {
		t.Errorf("only the cover's: %+v", k.Only)
	}
	if k.Sure.Of != 20 || k.Sure.Again != 1 || k.Sure.Kept != 0 {
		t.Errorf("surely the cover's: %+v", k.Sure)
	}
	again, with, margin := media.CoverMoods([]media.CoverReading{{two(r(), r()), two(r(), r()), two(&core.MediaResult{Sentiment: "positive"}, r())}})
	if again != 0 || with != 0.5 || margin != 0 {
		t.Errorf("moods: %v, %v, %v", again, with, margin)
	}
}
