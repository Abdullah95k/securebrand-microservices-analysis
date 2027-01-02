package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// Old posts that were read and wait only because their text changed leave the
// list: counted first, and only those of the platform asked for. Every other
// entry, the posts and their readings stay.
func TestSecondReadings(t *testing.T) {
	p, _, _ := trialPipeline(t, "http://127.0.0.1:1", "own/good")
	st, ctx := p.Store, context.Background()
	at := time.Now().Add(-40 * 24 * time.Hour).UTC().Truncate(time.Second)
	var items []*core.Item
	ids := []string{"yt:post:old1", "yt:post:old2", "yt:post:old3", "yt:post:unread", "yt:post:new", "yt:post:sent", "yt:post:claimed", "yt:post:both", "yt:post:again", "yt:post:gone",
		"tt:post:old", "yt:comment:old"}
	for _, id := range ids {
		it := &core.Item{ContentID: id, Platform: map[string]string{"yt": "youtube", "tt": "tiktok"}[id[:2]], Kind: core.KindPost, SourceID: id[:2] + ":account:1", ThreadID: id,
			CreatedAt: at, ObservedAt: at, Text: "عنوان مع وصفه", Status: core.StatusVisible, Version: 1}
		if strings.Contains(id, "comment") {
			it.Kind, it.ThreadID = core.KindComment, "yt:post:old1"
		}
		items = append(items, it)
	}
	if _, err := st.Ingest(ctx, items, func(it *core.Item) store.Plan {
		return store.Plan{Route: core.RoutePost, Lane: core.LaneBatch, Priority: core.PriorityHistory, Read: core.ReadPost}
	}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE analysis.analysis_queue SET reason = 'edit'`,
		`UPDATE analysis.content_index SET analyzed_hash = '\x01', analyzed_route = 'post' WHERE content_id <> 'yt:post:unread'`,
		`INSERT INTO analysis.analyses (created_at, content_id, version, is_current, purpose, platform, source_id, kind, route, lane, provider, model, prompt_version, taxonomy_version,
			schema_version, input_hash, analyzed_at, result)
			SELECT created_at, content_id, 1, content_id <> 'yt:post:gone', 'primary', 'youtube', 'yt:account:1', 'post', 'post', 'batch', 'p', 'm', 'p5', 't', 's5', '\x01', now(), '{}'
			FROM analysis.content_index WHERE content_id <> 'yt:post:unread'`,
		`UPDATE analysis.analysis_queue SET priority = 1 WHERE content_id = 'yt:post:new'`,
		`UPDATE analysis.analysis_queue SET request_id = gen_random_uuid() WHERE content_id = 'yt:post:sent'`,
		`UPDATE analysis.analysis_queue SET lease_until = now() + interval '1 hour' WHERE content_id = 'yt:post:claimed'`,
		`UPDATE analysis.analysis_queue SET lease_until = now() - interval '1 hour' WHERE content_id = 'yt:post:old3'`,
		`UPDATE analysis.analysis_queue SET reason = 'reanalyze' WHERE content_id = 'yt:post:again'`,
		`INSERT INTO analysis.analysis_queue (content_id, route, created_at, thread_id, lane, priority, reason)
			SELECT content_id, 'comment', created_at, thread_id, lane, 1, 'edit' FROM analysis.analysis_queue WHERE content_id = 'yt:post:both'`,
	} {
		if _, err := st.DB.Exec(ctx, q); err != nil {
			t.Fatal(err, q)
		}
	}
	state := func() (waiting string) {
		t.Helper()
		if err := st.DB.QueryRow(ctx, `SELECT string_agg(DISTINCT replace(content_id, 'post:', ''), ' ') FROM analysis.analysis_queue`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		return waiting
	}
	line := func(b *strings.Builder) string { return strings.Join(strings.Fields(b.String()), " ") }
	before := state()
	var b strings.Builder
	if err := secondReadings(ctx, st, "", false, &b); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"tiktok 1 1 1", "youtube 10 8 3", "nothing was changed"} {
		if !strings.Contains(line(&b), want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	if got := state(); got != before {
		t.Errorf("counting changed the list: %s", got)
	}
	// In steps of two.
	if n, err := st.DropSecondReadings(ctx, "yt", 2, time.Millisecond); err != nil || n != 3 {
		t.Fatalf("%d taken off, %v", n, err)
	}
	if got, want := state(), "tt:old yt:again yt:both yt:claimed yt:comment:old yt:gone yt:new yt:sent yt:unread"; got != want {
		t.Errorf("waiting: %s\nwant:    %s", got, want)
	}
	var posts, readings, done, queued int
	if err := st.DB.QueryRow(ctx, `SELECT (SELECT count(*) FROM analysis.content_items), (SELECT count(*) FROM analysis.analyses),
		count(*) FILTER (WHERE state = 'analyzed'), count(*) FILTER (WHERE state = 'queued') FROM analysis.content_index`).Scan(&posts, &readings, &done, &queued); err != nil {
		t.Fatal(err)
	}
	if posts != 12 || readings != 11 || done != 3 || queued != 9 {
		t.Errorf("%d items, %d readings, %d read and %d waiting", posts, readings, done, queued)
	}
	b.Reset()
	if err := secondReadings(ctx, st, "yt", true, &b); err != nil || !strings.Contains(line(&b), "0 posts of youtube taken off the list") || strings.Count(b.String(), "platform ") != 2 {
		t.Errorf("a second time: %v\n%s", err, b.String())
	}
	// The same record once more brings none of them back.
	items[0].Version, items[0].ObservedAt = 2, time.Now().UTC()
	if got, err := st.Ingest(ctx, items[:1], p.Plan); err != nil || got.Edited != 0 || got.Unchanged != 1 {
		t.Errorf("sent again: %+v, %v", got, err)
	}
	if strings.Contains(state(), "yt:old1") {
		t.Error("it is back on the list")
	}
}
