package main

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

func TestTagsOf(t *testing.T) {
	image, video, cover := prompt.Shown{Kind: prompt.ShownImage}, prompt.Shown{Kind: prompt.ShownVideo}, prompt.Shown{Kind: prompt.ShownCover}
	said := video
	said.Speech = "x"
	for _, c := range []struct {
		letters int
		shows   []prompt.Shown
		want    [2]string
	}{
		{59, nil, [2]string{"little", "nothing"}},
		{60, []prompt.Shown{cover}, [2]string{"some", "cover"}},
		{200, []prompt.Shown{image, cover}, [2]string{"some", "picture"}},
		{201, []prompt.Shown{image, video}, [2]string{"much", "silent"}},
		{0, []prompt.Shown{image, video, said}, [2]string{"little", "speech"}},
	} {
		if got := tagsOf(strings.Repeat("ن", c.letters)+" #وسم https://example.com/x 123", c.shows); got != c.want {
			t.Errorf("%d letters, %v: %v", c.letters, c.shows, got)
		}
	}
	if _, err := parseTags("little,long"); err == nil {
		t.Error("an unknown tag is taken")
	}
	if tags, err := parseTags("little, speech"); err != nil || !slices.Equal(tags, []string{"little", "speech"}) {
		t.Error(tags, err)
	}
}

// TestModelsWhere: two runs are put together, by what the posts show and how
// much they say themselves, and the page takes from both in turn.
func TestModelsWhere(t *testing.T) {
	p, _, tax := trialPipeline(t, "http://127.0.0.1:1")
	st, ctx := p.Store, context.Background()
	posts, _ := trialPosts(12)
	lengths := []int{10, 100, 300}
	for i, it := range posts {
		it.Text = strings.Repeat("ن", lengths[i%3])
	}
	comment := &core.Item{ContentID: "fb:comment:1", Platform: "facebook", Kind: core.KindComment, SourceID: "fb:page:1", ThreadID: posts[0].ContentID, ParentID: posts[0].ContentID,
		AuthorKey: []byte{9}, CreatedAt: posts[0].CreatedAt, ObservedAt: posts[0].ObservedAt, Text: "شكد سعره", Status: core.StatusVisible, Version: 1}
	if _, err := st.Ingest(ctx, append(slices.Clone(posts), comment), p.Plan); err != nil {
		t.Fatal(err)
	}
	// Posts 0 to 2 have a video in which something is said, 3 to 5 one without.
	for i, it := range posts[:6] {
		said := ""
		if i < 3 {
			said = "كلام في الفيديو"
		}
		if _, err := st.DB.Exec(ctx, `INSERT INTO analysis.media_analyses (media_id, owner_content_id, platform, kind, analyzed_at, provider, model, prompt_version,
				taxonomy_version, description, text_in_image, transcript, result)
			VALUES ($1, $2, $3, 'video', now(), 'fake', 'm', 'p5', 't1', 'A bridge.', '', $4, '{}')`, "m"+it.ContentID, it.ContentID, it.Platform, said); err != nil {
			t.Fatal(err)
		}
	}
	read := func(run, way string, pass, request int, id, mood string, seen bool) {
		t.Helper()
		var reading any = core.Result{Sentiment: mood, Topics: []string{"other"}}
		if seen {
			reading = store.SeenPost{Seen: store.SeenPicture{MediaID: "p" + id, Kind: "photo", Result: core.MediaResult{Description: "A river."}}}
		}
		if err := st.SaveTrialRequest(ctx, run, store.TrialRequest{Way: way, Pass: pass, Request: request, Model: "fake", Outcome: "ok", Texts: 1, Answered: 1},
			map[string]any{id: reading}, false); err != nil {
			t.Fatal(err)
		}
	}
	draw := func(run string, its []*core.Item, changed ...int) {
		t.Helper()
		var texts []store.TrialText
		for i, it := range its {
			route := core.RoutePost
			if it.Kind == core.KindComment {
				route = core.RouteComment
			}
			texts = append(texts, store.TrialText{ContentID: it.ContentID, CreatedAt: it.CreatedAt, Place: i + 1, Route: route, Request: i + 1})
		}
		if err := st.SaveTrialTexts(ctx, run, texts); err != nil {
			t.Fatal(err)
		}
		for i, it := range its {
			read(run, "today", 1, i+1, it.ContentID, "neutral", false)
			again, about := "neutral", "neutral"
			if it == posts[5] { // today's model doesn't know either
				again = "negative"
			}
			if slices.Contains(changed, i) {
				about = "positive"
			}
			read(run, "today", 2, i+1, it.ContentID, again, false)
			read(run, "today+about", 1, i+1, it.ContentID, about, false)
			if run == "w2" {
				read(run, "today+picture", 1, i+1, it.ContentID, "", true)
			}
		}
	}
	// Changed are 0, 1, 2 and 5 in the one run; in the other 0, which was in
	// the first run too, 6 and 9.
	draw("w1", append(slices.Clone(posts[:6]), comment), 0, 1, 2, 5, 6)
	draw("w2", append([]*core.Item{posts[0]}, posts[6:]...), 0, 1, 4)

	var b strings.Builder
	if err := writeWhere(ctx, &ew{w: &b}, st, []string{"w1", "w2"}); err != nil {
		t.Fatal(err)
	}
	rows := map[string]string{}
	for line := range strings.Lines(b.String()) {
		if f := strings.Fields(line); len(f) > 3 {
			name, rest, _ := strings.Cut(strings.Join(f, " "), " → ")
			if at := strings.LastIndex(name[:max(0, strings.LastIndex(name, " "))], " "); at > 0 {
				name, rest = name[:at], name[at+1:]+" → "+rest
			}
			if _, there := rows[name]; !there {
				rows[name] = rest
			}
		}
	}
	for name, want := range map[string]string{
		"all":                                 "12 8 → 50 +42 ±",
		"of run w1":                           "6 17 → 67 +50 ±",
		"of run w2":                           "6 0 → 33 +33 ±",
		"little text, or a video with speech": "6 0 → 83 +83 ±",
		"neither":                             "6 17 → 17 +0 ±",
		"under 60 letters":                    "4 0 → 75 +75 ±",
		"a video with speech":                 "3 0 → 100 +100 ± 0",
		"a video, no speech":                  "3 33 → 33 +0 ± 0",
		"pictures":                            "6 0 → 33 +33 ±",
	} {
		if !strings.HasPrefix(rows[name], want) {
			t.Errorf("%s: %q, not %q", name, rows[name], want)
		}
	}
	if t.Failed() || testing.Verbose() {
		t.Log(b.String())
	}
	for _, no := range []string{":post:", "bridge", "river", "كلام", "ننن"} {
		if strings.Contains(b.String(), no) {
			t.Errorf("%q is in the report", no)
		}
	}
	// One run prints it below its own report, one without such a way doesn't.
	b.Reset()
	if err := writeModelReport(ctx, &b, st, "w2"); err != nil || strings.Count(b.String(), "today+about: for which posts the reading changes (run w2)") != 1 {
		t.Error(err, b.String())
	}

	// The page: 1, 2 and 3 of the first run and its comment, of the second 2 and
	// 5, whose numbers begin above 1,000, in turn; not 6, where today's model
	// didn't say the same twice.
	places := func(n int, only ...string) (out []int, pairs *modelPairs) {
		t.Helper()
		pairs, err := modelPairsOf(ctx, st, "w1,w2", []string{"today+about"}, n, only...)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range pairs.pairs {
			out = append(out, x.text.Place)
		}
		return out, pairs
	}
	all, pairs := places(60)
	if !slices.Equal(all, []int{1, 1002, 2, 1005, 3, 7}) {
		t.Errorf("texts %v", all)
	}
	if few, other := places(3); !slices.Equal(few, []int{1, 1002, 2}) || other.code == pairs.code {
		t.Errorf("texts %v, code %s", few, other.code)
	}
	little, other := places(60, "little")
	if !slices.Equal(little, []int{1, 1002, 7, 1005}) || other.code == pairs.code {
		t.Errorf("texts %v of posts with little text, code %s", little, other.code)
	}
	b.Reset()
	if n, err := pairs.sheet(ctx, &b, st, tax); err != nil || n != 6 || !strings.Contains(b.String(), "A river.") || !strings.Contains(b.String(), "كلام في الفيديو") {
		t.Errorf("%d texts on the page, %v, or not what they show", n, err)
	}
	// Scored with the new reading better everywhere.
	line := pairs.code
	for _, x := range pairs.pairs {
		mark := "B"
		if x.otherFirst {
			mark = "A"
		}
		line += fmt.Sprintf(" %d%s", x.text.Place, mark)
	}
	b.Reset()
	if err := pairs.score(ctx, &b, st, line); err != nil {
		t.Fatal(err)
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	for _, want := range []string{"6 of 6 texts marked", "posts 5 5 0", "posts, little text 3 3 0", "posts, a video with speech 3 3 0", "posts, pictures 2 2 0", "comments 1 1 0"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	if err := other.score(ctx, io.Discard, st, line); err == nil {
		t.Error("the line of another page is taken")
	}
	// A text erased at the end of the first run moves no other number.
	if _, err := st.DB.Exec(ctx, `DELETE FROM analysis.model_trial_texts WHERE run = 'w1' AND place = 7`); err != nil {
		t.Fatal(err)
	}
	if left, again := places(60); !slices.Equal(left, []int{1, 1002, 2, 1005, 3}) || again.code != pairs.code {
		t.Errorf("texts %v after one was erased, code %s", left, again.code)
	}
	for _, bad := range [][]string{{"w1", "w1"}, {"w1", ""}, {"w1", "none"}} {
		if err := writeWhere(ctx, &ew{w: io.Discard}, st, bad); err == nil {
			t.Errorf("runs %q are taken", bad)
		}
	}
}
