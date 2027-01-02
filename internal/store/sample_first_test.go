package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// TestSampleFirst: with SampleFirst a round takes the waiting comments of the
// sample before the others always read, up to its part, every platform alike,
// and the top comments with few likes behind everything else new.
func TestSampleFirst(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Second)
	// 20 comments of the sample and 20 others on fb, 5 and 20 on tt; the
	// others have waited longer. One of fb's sample is old, one is read as top.
	add := func(code, what string, n, order, priority int, waited time.Duration) {
		t.Helper()
		var items []*core.Item
		for i := range n {
			it := comment(fmt.Sprintf("%s:comment:%s%02d", code, what, i), fmt.Sprintf("تعليق %s %d", what, i), at, what)
			it.Platform, it.ThreadID = map[string]string{"fb": "facebook", "tt": "tiktok"}[code], fmt.Sprintf("%s:post:%s%d", code, what, i/5)
			items = append(items, it)
		}
		if _, err := s.Ingest(ctx, items, plan); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET priority = $2, old_order = $3, enqueued_at = now() - make_interval(secs => $4)
			WHERE content_id LIKE $1`, code+":comment:"+what+"%", priority, order, waited.Seconds()); err != nil {
			t.Fatal(err)
		}
	}
	add("fb", "drawn", 20, core.OldSample, core.PriorityBackground, time.Hour)
	add("tt", "drawn", 5, core.OldSample, core.PriorityBackground, time.Hour)
	add("fb", "live", 20, core.OldComment, core.PriorityNormal, 2*time.Hour)
	add("tt", "live", 20, core.OldComment, core.PriorityNormal, 2*time.Hour)
	add("fb", "low", 10, core.OldComment, core.PriorityBackground, 3*time.Hour)
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET priority = 1 WHERE content_id = 'fb:comment:drawn00'`); err != nil {
		t.Fatal(err)
	}
	claim := func(ctx context.Context, limit int) string {
		t.Helper()
		cs, err := s.ClaimShared(ctx, core.LaneBatch, core.RouteComment, limit, time.Minute, 48*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]int{}
		var ids []string
		for _, c := range cs {
			what := strings.TrimRight(strings.Replace(c.Item.ContentID, ":comment:", " ", 1), "0123456789")
			if c.Sample != strings.HasSuffix(what, "drawn") && s.SampleFirst > 0 {
				t.Errorf("%s: Sample is %v", c.Item.ContentID, c.Sample)
			}
			got[what]++
			ids = append(ids, c.Item.ContentID)
		}
		if _, err := s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET lease_until = NULL WHERE content_id = ANY($1)`, ids); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(got)
	}
	for _, c := range []struct {
		name  string
		first float64
		ctx   context.Context
		limit int
		want  string
	}{
		{"off", 0, ctx, 10, "map[fb live:5 tt live:5]"},
		{"its part, the platforms in turns", 0.8, ctx, 10, "map[fb drawn:4 fb live:1 tt drawn:4 tt live:1]"},
		{"what one platform hasn't goes to the other", 0.5, ctx, 40, "map[fb drawn:15 fb live:10 tt drawn:5 tt live:10]"},
		{"then more of it, and the few likes last", 0.5, ctx, 70, "map[fb drawn:20 fb live:20 fb low:5 tt drawn:5 tt live:20]"},
		{"past the share of the day it goes on, those behind don't", 0.5, LiveOnly(ctx), 70, "map[fb drawn:20 fb live:20 tt drawn:5 tt live:20]"},
	} {
		s.SampleFirst = c.first
		if got := claim(c.ctx, c.limit); got != c.want {
			t.Errorf("%s: claimed %s, want %s", c.name, got, c.want)
		}
	}

	// A thread's other comments join, but not those behind while only what is
	// needed is paid.
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET thread_id = 'fb:post:one' WHERE content_id IN
		('fb:comment:drawn01', 'fb:comment:live01', 'fb:comment:low01')`); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		ctx  context.Context
		want int
	}{{OnlyNeeded(ctx), 2}, {ctx, 3}} {
		cs, err := s.ClaimThreads(c.ctx, core.LaneBatch, core.RouteComment, []string{"fb:post:one"}, []int{10}, 10, time.Minute, 0)
		if err != nil || len(cs) != c.want {
			t.Errorf("topped up with %d (%v), want %d", len(cs), err, c.want)
		}
		if _, err := s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET lease_until = NULL`); err != nil {
			t.Fatal(err)
		}
	}

	// The sample is found by its index, without the others.
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	var lines string
	if err := tx.QueryRow(ctx, `EXPLAIN (FORMAT json) SELECT q.content_id FROM analysis.analysis_queue q WHERE `+sampleWaiting+`
		AND split_part(q.content_id, ':', 1) = $3 ORDER BY q.enqueued_at LIMIT $4`, core.LaneBatch, core.RouteComment, "fb", 100, at).Scan(&lines); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(lines, "analysis_queue_sample_idx") {
		t.Errorf("the sample isn't read by its index:\n%s", lines)
	}
}

// TestLowTopsGoBack: a waiting top comment with a score under TopLater goes
// behind everything else new, and comes forward again when it has climbed. A
// brand comment, one of the sample and one being read stay where they are.
func TestLowTopsGoBack(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	s.CommentShare, s.CommentTop, s.ShortHolds = 0.10, 50, true
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	ids, drawn := outOfSample("fb:comment:low", 0.10, 5)
	brandPlan := func(it *core.Item) Plan {
		p := plan(it)
		if it.ContentID == ids[3] {
			p.Read = core.ReadBrand
		}
		return p
	}
	var items []*core.Item
	for i, score := range []int64{1, 2, 3, 1, 1} {
		items = append(items, counted(comment(ids[i], fmt.Sprintf("تعليق %d", i), at, fmt.Sprintf("u%d", i)), score))
	}
	items = append(items, counted(comment(drawn, "تعليق في العينة", at, "u9"), 1))
	if _, err := s.Ingest(ctx, items, brandPlan); err != nil {
		t.Fatal(err)
	}
	rank := func() {
		t.Helper()
		if _, err := s.RankComments(ctx, 50, 1, 100, brandPlan); err != nil {
			t.Fatal(err)
		}
	}
	rank()
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET lease_until = now() + interval '1 hour' WHERE content_id = $1`, ids[4]); err != nil {
		t.Fatal(err)
	}
	back := func(want int) {
		t.Helper()
		if n, err := s.SetLowTopsBack(ctx, core.RouteComment); err != nil || n != want {
			t.Fatalf("put back %d (%v), want %d", n, err, want)
		}
	}
	priorities := func(want ...int) {
		t.Helper()
		for i, id := range append(ids[:len(ids):len(ids)], drawn) {
			if p := count(t, s, `SELECT priority FROM analysis.analysis_queue WHERE content_id = $1`, id); p != want[i] {
				t.Errorf("comment %d waits at priority %d, want %d", i, p, want[i])
			}
		}
	}
	back(0) // off
	s.SampleFirst, s.TopLater = 0.8, 3
	back(2)
	priorities(2, 2, 1, 1, 1, 1)
	back(0)

	if _, err := s.UpsertCommentCounts(ctx, []core.CommentCounts{
		{ContentID: ids[0], PostID: "fb:post:1", Platform: "facebook", Score: 7, ObservedAt: at.Add(time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	rank()
	back(0)
	priorities(1, 2, 1, 1, 1, 1)
}
