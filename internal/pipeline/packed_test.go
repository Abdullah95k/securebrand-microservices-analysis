package pipeline_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// under is a comment on a post of a page.
func under(platform, page, post string, n int, text string) *core.Item {
	return &core.Item{ContentID: fmt.Sprintf("%s:comment:%s-%d", platform[:2], post, n), Platform: platform, Kind: core.KindComment,
		SourceID: page, ThreadID: post, ParentID: post, AuthorKey: []byte(fmt.Sprint(post, n)), CreatedAt: at, ObservedAt: at, Text: text,
		Status: core.StatusVisible, Version: 1}
}

func longPost(id, page, name string) *core.Item {
	return &core.Item{ContentID: id, Platform: "facebook", Kind: core.KindPost, SourceID: page, SourceName: name, CreatedAt: at.Add(-time.Hour),
		ObservedAt: at, Text: "خبر " + id, Status: core.StatusVisible, Version: 1}
}

// TestPackedGroups: small groups of one platform and place in line share a
// request up to the limit; nothing else does.
func TestPackedGroups(t *testing.T) {
	e := setup(t, func(c *config.Analysis) { c.Grouping.PackItems = 6 })
	claim := func(it *core.Item, pri, old, attempts int) store.Claimed {
		return store.Claimed{Item: *it, Route: core.RouteComment, Priority: pri, Old: old, Attempts: attempts}
	}
	var cs []store.Claimed
	add := func(platform, post string, n, pri, old, attempts int) {
		for i := range n {
			cs = append(cs, claim(under(platform, "fb:page:1", post, i, fmt.Sprintf("تعليق %s %d", post, i)), pri, old, attempts))
		}
	}
	add("facebook", "a", 2, core.PriorityNormal, 0, 0)
	add("facebook", "b", 3, core.PriorityNormal, 0, 0)
	add("facebook", "c", 2, core.PriorityNormal, 0, 0)  // doesn't fit beside a and b
	add("facebook", "d", 1, core.PriorityNormal, 0, 0)  // fills the first
	add("facebook", "e", 8, core.PriorityNormal, 0, 0)  // above the limit: alone
	add("tiktok", "f", 1, core.PriorityNormal, 0, 0)    // another platform
	add("facebook", "g", 1, core.PriorityUrgent, 0, 0)  // another place in line
	add("facebook", "h", 1, core.PriorityHistory, 2, 0) // old
	add("facebook", "i", 1, core.PriorityNormal, 0, 0)  // joins c
	got := e.p.PackedThreads(context.Background(), core.RouteComment, cs)
	want := []string{"a b d", "c i", "e", "f", "g", "h"}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("requests %q, want %q", got, want)
	}
	// An item retried alone after a failure stays alone.
	cs = nil
	add("facebook", "a", 1, core.PriorityNormal, 0, 0)
	add("facebook", "b", 1, core.PriorityNormal, 0, 2)
	cs[1].LastError = "refused: retried one by one"
	if got := e.p.PackedThreads(context.Background(), core.RouteComment, cs); len(got) != 2 {
		t.Errorf("requests %q, want two: a retried comment is asked alone", got)
	}
	e.p.Cfg.Grouping.PackItems = 0
	if got := e.p.PackedThreads(context.Background(), core.RouteComment, cs); len(got) != 2 {
		t.Errorf("requests %q without packing", got)
	}
}

// TestPackedRequest: comments of several posts go out in one request, each
// under its own post and page, and every answer reaches its own comment.
func TestPackedRequest(t *testing.T) {
	e := setup(t, func(c *config.Analysis) {
		c.Grouping.PackItems, c.Grouping.PostShortChars = 20, 0
		c.Topics.ShortNames, c.Answers.SkipEmpty = true, true
	})
	e.p.SetEntities(entities.New([]entities.Entity{{ID: "asiacell", Name: "Asiacell", Type: "brand"}, {ID: "zain", Name: "Zain", Type: "brand"}},
		[]entities.Alias{{Alias: "Asiacell", EntityID: "asiacell"}, {Alias: "Zain", EntityID: "zain"}}, nil))
	var mu sync.Mutex
	var asked []string
	e.primary.Refuse = func(r provider.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(r.User, "شبكتنا") {
			asked = append(asked, r.User)
		}
		return false
	}
	ctx := context.Background()
	e.ingest(t, longPost("fb:post:a", "fb:page:1", "Asiacell Iraq"), longPost("fb:post:b", "fb:page:2", "Zain Iraq"),
		under("facebook", "fb:page:1", "fb:post:a", 1, "شبكتنا ممتاز"), under("facebook", "fb:page:1", "fb:post:a", 2, "خايس"),
		under("facebook", "fb:page:2", "fb:post:b", 1, "شبكتنا زباله"), under("facebook", "fb:page:2", "fb:post:b", 2, "شكرا"))
	if err := e.p.SubmitBatches(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.p.PollBatches(ctx); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 1 || strings.Count(asked[0], "<thread>") != 2 {
		t.Fatalf("%d requests with these comments, want one with two threads: %q", len(asked), asked)
	}
	for id, want := range map[string][2]string{"fa:comment:fb:post:a-1": {"positive", "asiacell"}, "fa:comment:fb:post:a-2": {"negative", ""},
		"fa:comment:fb:post:b-1": {"negative", "zain"}, "fa:comment:fb:post:b-2": {"positive", ""}} {
		var mood, emotion, promptV, schemaV string
		if err := e.s.DB.QueryRow(ctx, `SELECT sentiment, emotion, prompt_version, schema_version FROM analysis.analyses WHERE content_id = $1 AND is_current`, id).
			Scan(&mood, &emotion, &promptV, &schemaV); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if mood != want[0] || emotion != "none" || promptV != prompt.PromptVersion+"+names+skip+threads" || schemaV != prompt.SchemaVersion+"+skip" {
			t.Errorf("%s: %s, %s, recorded as %s/%s", id, mood, emotion, promptV, schemaV)
		}
		if n := e.count(t, `SELECT count(*) FROM analysis.entity_mentions WHERE content_id = $1 AND entity_id = $2`, id, want[1]); n != map[bool]int{true: 1}[want[1] != ""] {
			t.Errorf("%s: %d mentions of %q: a page's own brand must stay with its comments", id, n, want[1])
		}
	}
}

// TestPackedSettings: a limit must be one that packing can use, and answers
// without empty fields are only for a provider that lets them.
func TestPackedSettings(t *testing.T) {
	for _, c := range []struct {
		name string
		edit func(*config.Analysis)
		ok   bool
	}{
		{"as it ships", func(*config.Analysis) {}, true},
		{"all on", func(a *config.Analysis) {
			a.Grouping.PackItems, a.Topics.ShortNames, a.Answers.SkipEmpty = 20, true, true
		}, true},
		{"one item", func(a *config.Analysis) { a.Grouping.PackItems = 1 }, false},
		{"above max_items", func(a *config.Analysis) { a.Grouping.PackItems = a.Grouping.MaxItems + 1 }, false},
		{"a strict provider", func(a *config.Analysis) {
			a.Answers.SkipEmpty = true
			r := a.Routes[core.RouteComment]
			r.Provider = "openai"
			a.Routes[core.RouteComment] = r
		}, false},
	} {
		full, err := config.Load("")
		if err != nil {
			t.Fatal(err)
		}
		c.edit(&full.Analysis)
		if err := full.Analysis.Validate(); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// TestCheaperWays: a way with its own grouping reads the same texts, and each
// reading comes back beside the others of its text.
func TestCheaperWays(t *testing.T) {
	e := setup(t, func(c *config.Analysis) { c.Grouping.PostShortChars = 0 })
	ctx := context.Background()
	e.ingest(t, longPost("fb:post:a", "fb:page:1", "A"), longPost("fb:post:b", "fb:page:2", "B"), longPost("fb:post:c", "fb:page:3", "C"),
		under("facebook", "fb:page:1", "fb:post:a", 1, "حلو"), under("facebook", "fb:page:1", "fb:post:a", 2, "خايس"),
		under("facebook", "fb:page:2", "fb:post:b", 1, "خايس"), under("facebook", "fb:page:3", "fb:post:c", 1, "وين الفرع؟"))
	if err := e.p.SubmitBatches(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.p.PollBatches(ctx); err != nil {
		t.Fatal(err)
	}
	items, err := e.s.SampleTexts(ctx, core.RouteComment, time.Now().Add(-48*time.Hour), 100, 5, 1)
	if err != nil || len(items) != 4 {
		t.Fatalf("%d texts: %v", len(items), err)
	}
	today, all := prompt.Form{IDs: prompt.TopicIDsTopics}, prompt.Form{IDs: prompt.TopicIDsTopics, ShortNames: true, SkipEmpty: true, Threads: true}
	trial := &pipeline.TopicIDsTrial{P: e.p, MaxUSD: 10, Ways: []pipeline.Way{{Name: "today", Form: today}, {Name: "today", Form: today}, {Name: "all", Form: all, Pack: 20}}}
	texts, ways, err := trial.Run(ctx, core.RouteComment, items)
	if err != nil {
		t.Fatal(err)
	}
	if len(texts) != 4 || ways[0].Requests != 3 || ways[2].Requests != 1 {
		t.Fatalf("%d texts in %d requests, packed in %d", len(texts), ways[0].Requests, ways[2].Requests)
	}
	for i, x := range texts {
		if x.Results[0] == nil || x.Results[2] == nil || x.Results[0].Sentiment != x.Results[2].Sentiment || x.Results[0].Intent != x.Results[2].Intent {
			t.Errorf("text %d: %+v, packed %+v", i, x.Results[0], x.Results[2])
		}
	}
	if n := pipeline.Unread(texts, 2); n != 0 {
		t.Errorf("%d texts without an answer", n)
	}
	found := map[string]int{}
	for _, f := range pipeline.Found(texts, 2) {
		found[f.Name] = f.Today
	}
	if found["negative"] != 2 || found["positive"] != 1 || found["topics"] != 4 || found["spam"] != 0 {
		t.Errorf("found %v", found)
	}
}
