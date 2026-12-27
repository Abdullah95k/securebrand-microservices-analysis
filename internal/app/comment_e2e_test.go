package app_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// TestLoudCommentsEndToEnd runs ingest (with the comments' metrics on)
// against real Postgres and Redpanda (owner D-093): comments outside the
// sample are held, the ranking job reads the post's top comments, and a
// content.metrics.v1 record that raises a held comment gets it read too.
// A comment below top_min_score stays held.
func TestLoudCommentsEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	e := newE2E(t, ctx, []string{"content"})
	c := &e.cfg.Analysis.Comments
	c.SampleShare, c.AlwaysTop, c.TopMinScore, c.MetricsTopic, c.RankEvery = 0.10, 2, 1, true, 200*time.Millisecond
	a := e.app
	a.Store.CommentShare, a.Store.CommentTop = c.SampleShare, c.AlwaysTop
	pf := fakePlatform{t: t, prod: e.prod}

	// Three comment IDs outside the 10% sample.
	var ids []string
	for n := 100; len(ids) < 3; n++ {
		if id := fmt.Sprintf("fb:comment:%d", n); !core.InSample(id, c.SampleShare) {
			ids = append(ids, id)
		}
	}
	quiet, liked, raised := ids[0], ids[1], ids[2]

	now := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	v := now.UnixMicro()
	text := func(s string) *contentv1.Text { return &contentv1.Text{Text: s, PlatformLanguage: "ar"} }
	visible := &contentv1.Status{Availability: contentv1.Availability_AVAILABILITY_VISIBLE}
	likes := func(n int64) *contentv1.Engagement { return &contentv1.Engagement{Likes: &contentv1.Count{Value: &n}} }
	comment := func(id string, counts *contentv1.Engagement) *contentv1.Comment {
		return &contentv1.Comment{Envelope: envelope("comment", id, id[len("fb:comment:"):], now, v), PostId: "fb:post:7",
			AccountId: "fb:account:9", Author: &contentv1.Author{Account: &contentv1.AccountRef{Id: "fb:account:5" + id[len(id)-2:]}},
			Text: text("حلو"), PublishedAt: published(now), Status: visible, Counts: counts}
	}
	pf.send(ctx, topics.ContentPost, "fb:post:7", &contentv1.Post{Envelope: envelope("post", "fb:post:7", "7", now, v),
		AccountId: "fb:account:9", Text: text("عرض جديد"), PublishedAt: published(now), Status: visible})
	pf.send(ctx, topics.ContentComment, "fb:post:7", comment(quiet, likes(0)))
	pf.send(ctx, topics.ContentComment, "fb:post:7", comment(liked, likes(2)))
	pf.send(ctx, topics.ContentComment, "fb:post:7", comment(raised, likes(0)))

	stop := e.run(t, ctx, "ingest")
	defer stop()

	reason := func(id string) string {
		var r string
		_ = a.DB.QueryRow(ctx, `SELECT coalesce(read_reason, '') FROM analysis.content_items WHERE content_id = $1`, id).Scan(&r)
		return r
	}
	// The liked comment is among the top 2 with a score of at least 1.
	waitFor(t, ctx, func() bool { return reason(liked) == core.ReadTop })
	if r := reason("fb:post:7"); r != core.ReadPost {
		t.Errorf("post read as %q", r)
	}
	if n := count(t, a, `SELECT count(*) FROM analysis.comment_holds WHERE read_at IS NULL`); n != 2 {
		t.Errorf("%d comments held unread, want 2", n)
	}

	// The platform counts likes on a held comment: it rises into the top 2.
	n := int64(5)
	pf.send(ctx, topics.ContentMetrics, "fb:post:7", &contentv1.Metrics{
		Envelope:   envelope("metrics", raised, raised[len("fb:comment:"):], now.Add(time.Minute), v+1),
		TargetKind: "comment", ParentId: "fb:post:7", Counts: &contentv1.Engagement{Likes: &contentv1.Count{Value: &n}}})
	waitFor(t, ctx, func() bool { return reason(raised) == core.ReadTop })
	if r := reason(quiet); r != "" {
		t.Errorf("a comment with no likes read as %q", r)
	}
	if n := count(t, a, `SELECT count(*) FROM analysis.comment_holds WHERE read_at IS NULL`); n != 1 {
		t.Errorf("%d comments held unread, want 1", n)
	}
}

// TestRanksTrimmedEndToEnd: with a limit, the rollup role takes what was
// counted before it out of the ranking by itself, and a post nobody counted
// for long.
func TestRanksTrimmedEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	e := newE2E(t, ctx, []string{"rollup"})
	e.cfg.Analysis.Comments.Ranks.Keep, e.cfg.Analysis.Comments.Ranks.Days = 2, 35
	a := e.app
	a.Store.RankKeep, a.Store.RankMin = 2, 1
	if _, err := a.DB.Exec(ctx, `INSERT INTO analysis.comment_ranks (content_id, post_id, platform, score, counted_at, updated_at)
		SELECT 'fb:comment:' || p * 10 + n, 'fb:post:' || p, 'facebook', n, now(), now() - p * interval '20 days'
		FROM generate_series(1, 2) p, generate_series(0, 5) n`); err != nil {
		t.Fatal(err)
	}
	stop := e.run(t, ctx, "rollup")
	defer stop()
	waitFor(t, ctx, func() bool { return count(t, a, `SELECT count(*) FROM analysis.comment_ranks`) == 2 })
	if n := count(t, a, `SELECT count(*) FROM analysis.comment_ranks WHERE content_id IN ('fb:comment:14', 'fb:comment:15')`); n != 2 {
		t.Errorf("%d of the best two are left", n)
	}
}
