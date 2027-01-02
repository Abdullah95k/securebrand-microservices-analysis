package pipeline_test

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// waitingThreads queues per comments on each of threads posts of a platform,
// queued from age ago on, the threads interleaved as their comments come in.
func waitingThreads(t *testing.T, e *env, code string, threads, per int, age time.Duration) {
	t.Helper()
	at := time.Now().UTC().Add(-age).Truncate(time.Second)
	for k := range threads {
		thread := fmt.Sprintf("%s:post:%d", code, k)
		var items []*core.Item
		for i := range per {
			items = append(items, &core.Item{ContentID: fmt.Sprintf("%s:comment:%d-%d", code, k, i), Platform: code, Kind: core.KindComment,
				SourceID: code + ":page:1", ThreadID: thread, ParentID: thread, AuthorKey: []byte{byte(k), byte(i)}, CreatedAt: at,
				ObservedAt: at, Text: fmt.Sprintf("تعليق رقم %d على المنشور %d", i, k), Status: core.StatusVisible, Version: 1})
		}
		e.ingest(t, items...)
		if _, err := e.s.DB.Exec(context.Background(), `UPDATE analysis.analysis_queue
			SET enqueued_at = $2::timestamptz + make_interval(secs => split_part(content_id, '-', 2)::int * 100 + $3) WHERE thread_id = $1`,
			thread, at, k); err != nil {
			t.Fatal(err)
		}
	}
}

// sent counts a platform's comments in a request.
func sent(t *testing.T, e *env, code string) int {
	t.Helper()
	return e.count(t, `SELECT count(*) FROM analysis.analysis_queue WHERE request_id IS NOT NULL AND split_part(content_id, ':', 1) = $1`, code)
}

// round sends one batch round and returns today's spend on comments by
// platform.
func round(t *testing.T, e *env) map[string]float64 {
	t.Helper()
	ctx := context.Background()
	if err := e.p.SubmitBatches(ctx); err != nil {
		t.Fatal(err)
	}
	by, err := e.s.SpendByPlatform(ctx, core.RouteComment, e.s.DayStart(time.Now()), store.LineDay)
	if err != nil {
		t.Fatal(err)
	}
	return by
}

// smallRounds claims 100 comments a round and tops them up with 100 more,
// ten to a request; capUSD is the comment route's daily cap (0: none). A
// round's 200 comments cost about $0.09.
func smallRounds(capUSD float64) func(*config.Analysis) {
	return func(c *config.Analysis) {
		c.Batch.MaxItems, c.Batch.TopUpItems, c.Grouping.MaxItems, c.Batch.MaxOpen = 100, 100, 10, 0
		r := c.Routes[core.RouteComment]
		r.DailyUSD = capUSD
		c.Routes[core.RouteComment] = r
	}
}

// TestMoneySharedWhenItEnds: the day's money ends inside a round. The
// platform whose comments waited longest took all of it (25 Dec 2026); now
// each platform has the same, whichever waited longer.
func TestMoneySharedWhenItEnds(t *testing.T) {
	for name, age := range map[string]time.Duration{"facebook waited longer": 30 * time.Hour, "facebook older than recent_first": 60 * time.Hour} {
		t.Run(name, func(t *testing.T) {
			e := setup(t, smallRounds(0.045))
			waitingThreads(t, e, "fb", 60, 10, age)
			waitingThreads(t, e, "tt", 60, 10, 3*time.Hour)
			by := round(t, e)
			if by["fb"] == 0 || math.Abs(by["fb"]-by["tt"]) > 0.003 || by["fb"]+by["tt"] > 0.045 {
				t.Fatalf("spent %v, want the same on both (within a request) and at most the cap", by)
			}
			if held := e.count(t, `SELECT count(*) FROM analysis.analysis_queue WHERE request_id IS NULL AND lease_until IS NOT NULL`); held != 0 {
				t.Fatalf("%d comments still claimed though no request carries them", held)
			}
		})
	}
}

// TestTopUpShared: a round's top-up goes to the threads of every platform in
// turns, not to those of the platform waiting longest first.
func TestTopUpShared(t *testing.T) {
	e := setup(t, smallRounds(0))
	waitingThreads(t, e, "fb", 60, 10, 30*time.Hour)
	waitingThreads(t, e, "tt", 60, 10, 3*time.Hour)
	round(t, e)
	fb, tt := sent(t, e, "fb"), sent(t, e, "tt")
	// 50 claimed each; the 100 more are 9 to a thread, so one thread apart.
	if fb+tt != 200 || max(fb, tt)-min(fb, tt) > 10 {
		t.Fatalf("sent fb %d, tt %d, want about 100 each", fb, tt)
	}
}

// TestLatePlatformCatchesUp: a platform whose comments come after another has
// had some of the day's money is served first until both had the same.
func TestLatePlatformCatchesUp(t *testing.T) {
	e := setup(t, smallRounds(0.15))
	waitingThreads(t, e, "fb", 60, 10, 30*time.Hour)
	if by := round(t, e); by["fb"] == 0 {
		t.Fatalf("spent %v, want a round of fb", by)
	}
	waitingThreads(t, e, "tt", 60, 10, time.Hour)
	before := sent(t, e, "fb")
	by := round(t, e)
	if by["tt"] == 0 || by["fb"]-by["tt"] > 0.1 {
		t.Fatalf("spent %v after the second round", by)
	}
	if fb, tt := sent(t, e, "fb")-before, sent(t, e, "tt"); tt <= fb {
		t.Fatalf("second round sent fb %d, tt %d, want more of tt", fb, tt)
	}
}

// TestShareLeftToOthers: what a platform has no comments for goes to the
// others.
func TestShareLeftToOthers(t *testing.T) {
	e := setup(t, smallRounds(0))
	waitingThreads(t, e, "fb", 60, 10, 30*time.Hour)
	waitingThreads(t, e, "tt", 1, 3, time.Hour)
	round(t, e)
	if fb, tt := sent(t, e, "fb"), sent(t, e, "tt"); tt != 3 || fb < 190 {
		t.Fatalf("sent fb %d, tt %d, want tt's 3 and the rest of the round fb's", fb, tt)
	}
}

// TestTurnsKeepLiveFirst: the turns are among requests of one priority: a
// platform with only the comment sample waiting doesn't come before another's
// live comments, though it has had less money.
func TestTurnsKeepLiveFirst(t *testing.T) {
	e := setup(t, smallRounds(0.005))
	waitingThreads(t, e, "fb", 8, 10, 30*time.Hour)
	waitingThreads(t, e, "tt", 8, 10, 40*time.Hour)
	if _, err := e.s.DB.Exec(context.Background(), `UPDATE analysis.analysis_queue SET priority = $1 WHERE split_part(content_id, ':', 1) = 'tt'`,
		core.PriorityBackground); err != nil {
		t.Fatal(err)
	}
	round(t, e)
	if fb, tt := sent(t, e, "fb"), sent(t, e, "tt"); fb == 0 || tt != 0 {
		t.Fatalf("sent fb %d, tt %d, want fb's live comments only", fb, tt)
	}
}

// TestOldPostsBeforeOldComments: with history.newest_first a round's money
// goes to the old posts first, also when another platform with only old
// comments has had less of it today.
func TestOldPostsBeforeOldComments(t *testing.T) {
	for _, newest := range []bool{true, false} {
		e := setup(t, func(c *config.Analysis) {
			smallRounds(0.02)(c)
			c.History.BudgetShare, c.Comments.SampleBudgetShare = 1, 1
		})
		e.s.NewestFirst = newest
		ctx := context.Background()
		at := time.Now().UTC().Add(-20 * 24 * time.Hour).Truncate(time.Second)
		var posts []*core.Item
		for i := range 60 {
			posts = append(posts, &core.Item{ContentID: fmt.Sprintf("fb:post:%d", i), Platform: "facebook", Kind: core.KindPost,
				SourceID: fmt.Sprintf("fb:page:%d", i/10), AuthorKey: []byte{byte(i)}, CreatedAt: at, ObservedAt: at,
				Text: fmt.Sprintf("منشور قصير رقم %d", i), Status: core.StatusVisible, Version: 1})
		}
		e.ingest(t, posts...)
		waitingThreads(t, e, "tt", 6, 10, 20*24*time.Hour)
		if _, err := e.s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET priority = $1`, core.PriorityHistory); err != nil {
			t.Fatal(err)
		}
		if err := e.s.RecordCall(ctx, store.RequestRow{ID: uuid.New(), Route: core.RouteComment, Lane: core.LaneBatch, Provider: "p", Model: "m",
			ContentIDs: []string{"fb:comment:earlier"}}, store.RequestOutcome{CostUSD: 0.012}); err != nil {
			t.Fatal(err)
		}
		round(t, e)
		fb, tt := sent(t, e, "fb"), sent(t, e, "tt")
		if newest && (fb == 0 || tt != 0) {
			t.Errorf("newest first: sent %d old posts and %d old comments, want posts only while the money lasts", fb, tt)
		}
		if !newest && tt == 0 {
			t.Errorf("switch off: sent %d old posts and %d old comments, want the platform with less money first", fb, tt)
		}
	}
}

// TestNewPostsBeforeComments (batch.posts_first): a round's money goes to the
// new short posts first, also when another platform's comments waited longer
// and it has had less of the money today.
func TestNewPostsBeforeComments(t *testing.T) {
	for _, first := range []bool{true, false} {
		e := setup(t, func(c *config.Analysis) {
			smallRounds(0.02)(c)
			c.Batch.PostsFirst = first
		})
		e.s.PostsFirst = first
		waitingThreads(t, e, "tt", 60, 10, 30*time.Hour)
		at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
		var posts []*core.Item
		for i := range 60 {
			posts = append(posts, &core.Item{ContentID: fmt.Sprintf("fb:post:%d", i), Platform: "facebook", Kind: core.KindPost,
				SourceID: fmt.Sprintf("fb:page:%d", i/10), AuthorKey: []byte{byte(i)}, CreatedAt: at, ObservedAt: at,
				Text: fmt.Sprintf("منشور قصير رقم %d", i), Status: core.StatusVisible, Version: 1})
		}
		e.ingest(t, posts...)
		if err := e.s.RecordCall(context.Background(), store.RequestRow{ID: uuid.New(), Route: core.RouteComment, Lane: core.LaneBatch, Provider: "p", Model: "m",
			ContentIDs: []string{"fb:comment:earlier"}}, store.RequestOutcome{CostUSD: 0.012}); err != nil {
			t.Fatal(err)
		}
		round(t, e)
		fb, tt := sent(t, e, "fb"), sent(t, e, "tt")
		if first && (fb == 0 || tt != 0) {
			t.Errorf("posts first: sent %d posts and %d comments, want posts only while the money lasts", fb, tt)
		}
		if !first && tt == 0 {
			t.Errorf("switch off: sent %d posts and %d comments, want the platform with less money first", fb, tt)
		}
	}
}

// TestSampleFirstRound: with comments.sample_first a round pays the sample's
// requests first, with its part of the open money, though they wait at
// background priority; the rest is the live comments'. Off, the live ones
// have it all.
func TestSampleFirstRound(t *testing.T) {
	for _, first := range []float64{0, 0.5} {
		e := setup(t, smallRounds(0.007))
		e.s.SampleFirst = first
		waitingThreads(t, e, "fb", 16, 10, 30*time.Hour)
		if _, err := e.s.DB.Exec(context.Background(), `UPDATE analysis.analysis_queue q SET priority = CASE WHEN s.drawn THEN $1::int ELSE $2::int END,
			old_order = CASE WHEN s.drawn THEN $3::int ELSE $4::int END
			FROM (SELECT content_id, right(thread_id, 1)::int % 2 = 0 AS drawn FROM analysis.analysis_queue) s WHERE s.content_id = q.content_id`,
			core.PriorityBackground, core.PriorityNormal, core.OldSample, core.OldComment); err != nil {
			t.Fatal(err)
		}
		spent := round(t, e)
		drawn := e.count(t, `SELECT count(*) FROM analysis.analysis_queue WHERE request_id IS NOT NULL AND old_order = $1`, core.OldSample)
		live := e.count(t, `SELECT count(*) FROM analysis.analysis_queue WHERE request_id IS NOT NULL AND old_order <> $1`, core.OldSample)
		if first == 0 && (drawn != 0 || live == 0) {
			t.Errorf("off: sent %d of the sample and %d live, want live ones only", drawn, live)
		}
		if first > 0 && (drawn == 0 || live == 0 || drawn > live+20 || live > drawn+20) {
			t.Errorf("on: sent %d of the sample and %d live, want about half each ($%.4f)", drawn, live, spent["fb"])
		}
		if held := e.count(t, `SELECT count(*) FROM analysis.analysis_queue WHERE request_id IS NULL AND lease_until IS NOT NULL`); held != 0 {
			t.Errorf("%d comments still claimed though no request carries them", held)
		}
	}
}
