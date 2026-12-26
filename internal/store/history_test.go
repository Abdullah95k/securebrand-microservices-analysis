package store

import (
	"context"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// TestClaimHistoryLast: history is claimed after the comment sample, however
// long it has waited, and not at all with NoHistory or LiveOnly. It doesn't
// count in the queue's age.
func TestClaimHistoryLast(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	byID := map[string]int{"fb:comment:old": core.PriorityHistory, "fb:comment:sample": core.PriorityBackground, "fb:comment:live": core.PriorityNormal}
	pl := func(it *core.Item) Plan {
		p := plan(it)
		p.Priority = byID[it.ContentID]
		return p
	}
	if _, err := s.Ingest(ctx, []*core.Item{comment("fb:comment:old", "قديم", at, "h1"), comment("fb:comment:sample", "عينة", at, "h2"),
		comment("fb:comment:live", "مباشر", at, "h3")}, pl); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET enqueued_at = now() - interval '50 hours' WHERE content_id = 'fb:comment:old'`); err != nil {
		t.Fatal(err)
	}
	stats, err := s.Stats(ctx)
	if err != nil || len(stats) != 1 || stats[0].Depth != 3 || stats[0].OldestAge > time.Hour {
		t.Fatalf("queue %+v (%v): want 3 entries, the age without history", stats, err)
	}
	take := func(ctx context.Context, limit int, want ...string) {
		t.Helper()
		cs, err := s.ClaimShared(ctx, core.LaneBatch, core.RouteComment, limit, time.Minute, 48*time.Hour)
		if err != nil || len(cs) != len(want) {
			t.Fatalf("claimed %d (%v), want %v", len(cs), err, want)
		}
		for i, c := range cs {
			if c.Item.ContentID != want[i] {
				t.Fatalf("claim %d is %s, want %s", i, c.Item.ContentID, want[i])
			}
		}
	}
	take(LiveOnly(ctx), 10, "fb:comment:live")
	take(NoHistory(ctx), 10, "fb:comment:sample")
	take(NoHistory(ctx), 10)
	if more, err := s.ClaimThreads(NoHistory(ctx), core.LaneBatch, core.RouteComment, []string{"fb:post:1"}, []int{10}, 10, time.Minute, 0); err != nil || len(more) != 0 {
		t.Fatalf("a top-up without history took %d (%v)", len(more), err)
	}
	take(ctx, 10, "fb:comment:old")
}

// TestTopCommentStaysHistory: an old comment waiting in the sample that
// climbs into its post's top comments is read as top, but stays behind
// everything else.
func TestTopCommentStaysHistory(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	s.CommentShare, s.CommentTop = 1, 3
	at := time.Now().UTC().Add(-10 * 24 * time.Hour).Truncate(time.Second)
	old := func(it *core.Item) Plan {
		p := plan(it)
		p.Priority = core.PriorityHistory
		return p
	}
	if _, err := s.Ingest(ctx, []*core.Item{counted(comment("fb:comment:old", "قديم", at, "h1"), 100)}, old); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RankComments(ctx, 3, 1, 100, old); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.analysis_queue q JOIN analysis.content_items c USING (content_id)
		WHERE c.read_reason = 'top' AND q.priority = $1`, core.PriorityHistory); n != 1 {
		t.Fatal("the old top comment left history's priority, or isn't read as top")
	}
}

// TestHistoryMigration: 00053 moves what already waits and was old when it
// came behind everything, and leaves new items, entries in a batch or held
// by a claim, the real-time lane and other reasons alone.
func TestHistoryMigration(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	migrateTo(t, s, 52)
	add := func(id string, age time.Duration, lane string, priority int, reason, extra string) {
		t.Helper()
		if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.analysis_queue (content_id, route, created_at, lane, priority, reason, enqueued_at)
			VALUES ($1, 'post', now() - make_interval(secs => $2), $3, $4, $5, now())`, id, age.Seconds(), lane, priority, reason); err != nil {
			t.Fatal(err)
		}
		if extra != "" {
			if _, err := s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET `+extra+` WHERE content_id = $1`, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	const day = 24 * time.Hour
	want := map[string]int{"old": 3, "old-sample": 3, "lease-over": 3, "new": 1, "sent": 1, "held": 1, "realtime": 0, "again": 2}
	add("old", 40*day, core.LaneBatch, 1, "new", "")
	add("old-sample", 4*day, core.LaneBatch, 2, "new", "")
	add("lease-over", 4*day, core.LaneBatch, 1, "new", "lease_until = now() - interval '1 minute'")
	add("new", 2*day, core.LaneBatch, 1, "new", "")
	add("sent", 40*day, core.LaneBatch, 1, "new", "request_id = gen_random_uuid()")
	add("held", 40*day, core.LaneBatch, 1, "new", "lease_until = now() + interval '1 hour'")
	add("realtime", 40*day, core.LaneRealtime, 0, "new", "")
	add("again", 40*day, core.LaneBatch, 2, "reanalysis", "")
	migrateTo(t, s, 53)
	for id, p := range want {
		if got := count(t, s, `SELECT priority FROM analysis.analysis_queue WHERE content_id = $1`, id); got != p {
			t.Errorf("%s: priority %d, want %d", id, got, p)
		}
	}
}
