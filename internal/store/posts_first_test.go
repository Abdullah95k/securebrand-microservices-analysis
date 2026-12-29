package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// queuePosts queues n short posts of a platform code on the comment route,
// published an hour ago, enqueued from enqueued on, a second apart.
func queuePosts(t *testing.T, s *Store, code string, n int, enqueued time.Time, priority int) {
	t.Helper()
	ctx := context.Background()
	at := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	var items []*core.Item
	for i := range n {
		items = append(items, &core.Item{ContentID: fmt.Sprintf("%s:post:%d-%d", code, priority, i), Platform: code, Kind: core.KindPost, SourceID: code + ":page:1",
			AuthorKey: []byte(code), CreatedAt: at, ObservedAt: at, Text: "منشور قصير", Status: core.StatusVisible})
	}
	if _, err := s.Ingest(ctx, items, func(*core.Item) Plan {
		return Plan{Route: core.RouteComment, Lane: core.LaneBatch, Priority: priority, Read: core.ReadPost}
	}); err != nil {
		t.Fatal(err)
	}
	for i, it := range items {
		if _, err := s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET enqueued_at = $2 WHERE content_id = $1`,
			it.ContentID, enqueued.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
}

// TestPostsFirst (batch.posts_first): a claim of the comment route takes the
// new short posts before comments that have waited longer, the platforms in
// turns, then shares what they leave among the comments. An old post keeps
// its place behind every live entry. Off, all stand in one line.
func TestPostsFirst(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	fill := func(s *Store) {
		queueComments(t, s, "fb", 30, now.Add(-50*time.Minute), core.PriorityNormal)
		queueComments(t, s, "tt", 30, now.Add(-50*time.Minute), core.PriorityNormal)
		queuePosts(t, s, "fb", 2, now.Add(-2*time.Minute), core.PriorityNormal)
		queuePosts(t, s, "tt", 6, now.Add(-3*time.Minute), core.PriorityNormal)
		queuePosts(t, s, "ig", 1, now.Add(-40*time.Minute), core.PriorityHistory)
	}
	claim := func(s *Store, limit int) (posts, comments []Claimed) {
		t.Helper()
		cs, err := s.ClaimShared(ctx, core.LaneBatch, core.RouteComment, limit, time.Minute, 48*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if len(cs) != limit {
			t.Fatalf("claimed %d of %d", len(cs), limit)
		}
		for i, c := range cs {
			if c.Item.Kind != core.KindPost {
				comments = append(comments, c)
			} else if posts = append(posts, c); len(comments) > 0 {
				t.Errorf("post %s at place %d, after a comment", c.Item.ContentID, i)
			}
		}
		return posts, comments
	}

	s := testStore(t)
	fill(s)
	if posts, _ := claim(s, 6); len(posts) != 0 {
		t.Errorf("off: claimed %d posts, want the comments that waited longer", len(posts))
	}
	s.PostsFirst = true
	// Fewer places than posts: two each, then tt's others.
	if posts, comments := claim(s, 5); claimedByPlatform(posts) != "fb=2 tt=3 " || len(comments) != 0 {
		t.Errorf("claimed posts %sand %d comments, want fb=2 tt=3 and none", claimedByPlatform(posts), len(comments))
	}
	// The posts left, then comments of both platforms alike.
	if posts, comments := claim(s, 13); claimedByPlatform(posts) != "tt=3 " || claimedByPlatform(comments) != "fb=5 tt=5 " {
		t.Errorf("claimed posts %sand comments %s, want tt=3 and fb=5 tt=5", claimedByPlatform(posts), claimedByPlatform(comments))
	}
	// No new post is left: the live comments, and the old post behind them.
	cs, err := s.ClaimShared(ctx, core.LaneBatch, core.RouteComment, 100, time.Minute, 48*time.Hour)
	if err != nil || len(cs) != 60-6-10+1 || cs[len(cs)-1].Item.ContentID != "ig:post:3-0" {
		t.Fatalf("claimed %d (%s), %v; want 44 comments, then the old post", len(cs), claimedByPlatform(cs), err)
	}

	// Another route keeps its line, and the posts are found by their index.
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, `EXPLAIN SELECT q.content_id FROM analysis.analysis_queue q WHERE `+newPostsWaiting, core.LaneBatch, core.RouteComment)
	if err != nil {
		t.Fatal(err)
	}
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line + "\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.String(), "analysis_queue_live_posts_idx") {
		t.Errorf("the new posts aren't read by their index:\n%s", plan.String())
	}
}
