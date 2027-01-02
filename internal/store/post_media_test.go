package store

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// TestPostsMedia: what was read in a post's files, the first announced first,
// with the platform's captions; and the texts a comparison may draw.
func TestPostsMedia(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().Add(-3 * time.Hour)
	var items []*core.Item
	var results []ItemResult
	p := core.Provenance{Provider: "p", Model: "m", PromptVersion: "p5", TaxonomyVersion: "t1", AnalyzedAt: time.Now()}
	for i := range 3 {
		post := fmt.Sprintf("fb:post:%d", i)
		for _, it := range []*core.Item{
			{ContentID: post, Kind: core.KindPost, Text: "منشور"},
			{ContentID: fmt.Sprintf("fb:comment:%d", i), Kind: core.KindComment, ParentID: post, Text: "تعليق"},
		} {
			it.Platform, it.SourceID, it.ThreadID, it.AuthorKey = "facebook", "fb:page:1", post, []byte{1}
			it.CreatedAt, it.ObservedAt, it.Status, it.Version = at, at, core.StatusVisible, 1
			if i == 1 && it.Kind == core.KindPost {
				it.Captions = "كلام الفيديو"
			}
			items = append(items, it)
			route := core.RouteComment
			if it.Kind == core.KindPost {
				route = core.RoutePost
			}
			results = append(results, ItemResult{Item: *it, Route: route, InputHash: it.InputHash(), Result: core.Result{Sentiment: "neutral"}, Prov: p})
		}
	}
	if _, err := s.Ingest(ctx, items, plan); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriteResults(ctx, results, RequestOutcome{}); err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct{ id, kind, role, received, desc string }{
		{"a", "image", "content", "2 hours", "First."}, {"b", "cover", "cover", "3 hours", "Cover."}, {"c", "image", "content", "1 hour", ""},
	} {
		if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.media_jobs (media_id, owner_content_id, platform, source_id, kind, role, bucket, key, ack_format, state, received_at)
			VALUES ($1, 'fb:post:0', 'facebook', 'fb:page:1', $2, $3, 'b', 'k', 'fb', 'done', now() - $4::interval)`, m.id, m.kind, m.role, m.received); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.media_analyses (media_id, owner_content_id, platform, kind, analyzed_at, provider, model, prompt_version,
			taxonomy_version, description, result) VALUES ($1, 'fb:post:0', 'facebook', $2, now(), 'p', 'm', 'p5', 't1', nullif($3, ''), '{}')`, m.id, m.kind, m.desc); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.PostsMedia(ctx, []string{"fb:post:0", "fb:post:1", "fb:post:2"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]PostMedia{
		"fb:post:0": {{MediaID: "b", Kind: "cover", Role: "cover", Description: "Cover."}, {MediaID: "a", Kind: "image", Role: "content", Description: "First."},
			{MediaID: "c", Kind: "image", Role: "content"}},
		"fb:post:1": {{Speech: "كلام الفيديو"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v", got)
	}
	for _, route := range []string{core.RoutePost, core.RouteComment} {
		all, err := s.SampleTextsEvenly(ctx, route, at.Add(-time.Hour), 10, 5, 1)
		if err != nil || len(all) != 3 {
			t.Errorf("%s: %d texts, %v", route, len(all), err)
		}
		some, err := s.SampleTextsWithMedia(ctx, route, at.Add(-time.Hour), 10, 5, 1)
		if err != nil || len(some) != 1 || some[0].ThreadID != "fb:post:0" {
			t.Errorf("%s with media: %+v, %v", route, some, err)
		}
	}
}
