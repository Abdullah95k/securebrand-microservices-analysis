package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// TestPostsToTheirRoute: a post longer than post_short_chars that waits on
// the comments' route goes to the posts', in the same place; one that waits
// on both keeps one entry; one read with this text already waits no more.
// Short posts, comments and an entry a request carries stay.
func TestPostsToTheirRoute(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	at := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	long := strings.Repeat("وصف ", 100)
	var items []*core.Item
	for id, text := range map[string]string{"yt:post:short": "عنوان", "yt:post:long": long, "yt:post:both": long, "yt:post:read": long, "yt:post:sent": long} {
		items = append(items, &core.Item{ContentID: id, Platform: "youtube", Kind: core.KindPost, SourceID: "yt:channel:1", ThreadID: id,
			AuthorKey: []byte("a"), CreatedAt: at, ObservedAt: at, Text: text, Status: core.StatusVisible})
	}
	items = append(items, &core.Item{ContentID: "yt:comment:1", Platform: "youtube", Kind: core.KindComment, SourceID: "yt:channel:1", ThreadID: "yt:post:long",
		AuthorKey: []byte("b"), CreatedAt: at, ObservedAt: at, Text: long, Status: core.StatusVisible})
	// As they stood before: every one on the comments' route.
	if _, err := s.Ingest(ctx, items, func(*core.Item) Plan {
		return Plan{Route: core.RouteComment, Lane: core.LaneBatch, Priority: core.PriorityNormal, Read: core.ReadPost}
	}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE analysis.analysis_queue SET enqueued_at = now() - interval '20 hours', attempts = 1`,
		`INSERT INTO analysis.analysis_queue (content_id, route, created_at, thread_id, lane, priority, reason)
			SELECT content_id, 'post', created_at, thread_id, lane, 3, 'edit' FROM analysis.analysis_queue WHERE content_id = 'yt:post:both'`,
		`UPDATE analysis.content_index SET state = 'analyzed', analyzed_hash = text_hash WHERE content_id = 'yt:post:read'`,
		`UPDATE analysis.analysis_queue SET request_id = gen_random_uuid(), lease_until = now() + interval '1 hour' WHERE content_id = 'yt:post:sent'`,
	} {
		if _, err := s.DB.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	moved, done, err := s.PostsToTheirRoute(ctx, 280, 100)
	if err != nil {
		t.Fatal(err)
	}
	if moved != 2 || done != 1 {
		t.Errorf("moved %d, read already %d, want 2 and 1", moved, done)
	}
	waits := func() string {
		t.Helper()
		var got string
		if err := s.DB.QueryRow(ctx, `SELECT string_agg(split_part(content_id, ':', 2) || ' ' || split_part(content_id, ':', 3) || ' ' || route, ', ' ORDER BY content_id, route)
			FROM analysis.analysis_queue`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got, want := waits(), "comment 1 comment, post both post, post long post, post sent comment, post short comment"; got != want {
		t.Errorf("waiting: %s\nwant:    %s", got, want)
	}
	var kept int
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.analysis_queue WHERE route = 'post' AND priority = 1 AND source_id IS NULL
		AND (content_id = 'yt:post:both' OR attempts = 1 AND enqueued_at < now() - interval '19 hours')`).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if kept != 2 {
		t.Errorf("%d of 2 kept their place in the line", kept)
	}
	if moved, done, err = s.PostsToTheirRoute(ctx, 280, 100); err != nil || moved+done != 0 {
		t.Errorf("a second time: moved %d, read already %d, %v", moved, done, err)
	}
	// The limit goes down to 0: short posts belong there too.
	if moved, done, err = s.PostsToTheirRoute(ctx, 0, 100); err != nil || moved != 1 || done != 0 {
		t.Errorf("with 0: moved %d, read already %d, %v, want the short one", moved, done, err)
	}
}
