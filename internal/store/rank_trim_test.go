package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// ranked gives a post's ranking as "id:score", the best first.
func ranked(t *testing.T, s *Store, post string) string {
	t.Helper()
	return strings.Join(lines(t, s, `SELECT regexp_replace(content_id, '^.*:', '') || ':' || score FROM analysis.comment_ranks
		WHERE post_id = $1 ORDER BY score DESC, content_id`, post), " ")
}

// TestRankKeep: with a limit, the ranking has a row only for a post's best
// comments with a like, and one that climbs is still read. A deleted comment's
// mark stays.
func TestRankKeep(t *testing.T) { bothHolds(t, testRankKeep) }

func testRankKeep(t *testing.T, s *Store) {
	ctx := context.Background()
	s.CommentShare, s.CommentTop, s.ShortHolds, s.RankKeep, s.RankMin = 0.000001, 2, true, 3, 1
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	const post = "fb:post:1"
	id := func(n int) string { return fmt.Sprintf("fb:comment:%d", n) }
	counts := func(minutes int, scores map[int]int64) {
		t.Helper()
		var cs []core.CommentCounts
		for n := range 10 {
			if v, ok := scores[n]; ok {
				cs = append(cs, core.CommentCounts{ContentID: id(n), PostID: post, Platform: "facebook", Score: v, ObservedAt: at.Add(time.Duration(minutes) * time.Minute)})
			}
		}
		if _, err := s.UpsertCommentCounts(ctx, cs); err != nil {
			t.Fatal(err)
		}
	}
	rank := func(posts, read int) {
		t.Helper()
		run, err := s.RankComments(ctx, 2, 1, 100, plan)
		if err != nil {
			t.Fatal(err)
		}
		if run.Posts != posts || run.Read["facebook"][core.ReadTop] != read {
			t.Errorf("ranked: %+v, want %d posts and %d read", run, posts, read)
		}
	}
	want := func(what, want string) {
		t.Helper()
		if got := ranked(t, s, post); got != want {
			t.Errorf("%s: %q, want %q", what, got, want)
		}
	}

	var items []*core.Item
	for n, score := range []int64{0, 5, 5, 0, 1, 7, 5} {
		items = append(items, counted(comment(id(n), fmt.Sprintf("تعليق %d", n), at, "u"), score))
	}
	if _, err := s.Ingest(ctx, items, plan); err != nil {
		t.Fatal(err)
	}
	// 5 pushes 4 out, which the ranking does; 6 has no place among three.
	want("as they came", "5:7 1:5 2:5 4:1")
	rank(1, 2)
	want("ranked", "5:7 1:5 2:5")

	// Nothing new is on the list when a comment without a place comes again.
	counts(1, map[int]int64{0: 0, 3: 0, 6: 5})
	rank(0, 0)
	// One without a row climbs: read, and the third is pushed out.
	counts(2, map[int]int64{3: 9})
	rank(1, 1)
	want("3 climbed", "3:9 5:7 1:5")
	// One that lost its likes goes, and its place is free for the next.
	counts(3, map[int]int64{1: 0})
	rank(1, 0)
	want("1 lost its likes", "3:9 5:7")
	counts(4, map[int]int64{2: 5})
	rank(1, 0)
	want("2 again", "3:9 5:7 2:5")

	// A deletion is remembered below every place, and counts alone don't
	// bring the comment back.
	s.HoldsGo = true
	gone := comment(id(6), "", at, "")
	gone.Status, gone.ObservedAt = core.StatusDeleted, at.Add(5*time.Minute)
	if _, err := s.Ingest(ctx, []*core.Item{gone}, plan); err != nil {
		t.Fatal(err)
	}
	counts(6, map[int]int64{6: 90})
	rank(1, 0)
	want("6 deleted", "3:9 5:7 2:5 6:-1")

	// Without the limit every comment has its row, as before.
	s.RankKeep = 0
	counts(7, map[int]int64{0: 0, 4: 1})
	rank(1, 0)
	want("without the limit", "3:9 5:7 2:5 4:1 0:0 6:-1")
}

// TestTrimRanks: the pass over all posts takes what was counted before the
// limit, in small steps, and the posts nobody counted for long; marks stay.
func TestTrimRanks(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	defer func(n int) { rankTrimAtOnce = n }(rankTrimAtOnce)
	rankTrimAtOnce = 7
	fill := func() {
		t.Helper()
		for _, q := range []string{`TRUNCATE analysis.comment_ranks`,
			// Seven posts of 20 comments, scores 0 to 19; the comments of an odd one
			// were counted 40 days ago, but for one of post 5.
			`INSERT INTO analysis.comment_ranks (content_id, post_id, platform, score, counted_at, updated_at)
				SELECT 'fb:comment:' || p * 100 + n, 'fb:post:' || p, 'facebook', n, now(),
					now() - CASE WHEN p % 2 = 1 AND NOT (p = 5 AND n = 19) THEN interval '40 days' ELSE interval '1 day' END
				FROM generate_series(1, 7) p, generate_series(0, 19) n`,
			`INSERT INTO analysis.comment_ranks (content_id, post_id, platform, score, counted_at, updated_at)
				SELECT 'fb:comment:9' || p, 'fb:post:' || p, 'facebook', -1, now(), now() - interval '40 days' FROM generate_series(1, 2) p`} {
			if _, err := s.DB.Exec(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
	}
	pass := func(since time.Time) (steps int, gone int64) {
		t.Helper()
		for after := ""; ; {
			last, n, err := s.TrimRanks(ctx, after, 3, since)
			if err != nil {
				t.Fatal(err)
			}
			steps, gone = steps+1, gone+n
			if after = last; after == "" {
				return steps, gone
			}
		}
	}

	fill()
	s.RankMin = 1
	if steps, gone := pass(time.Time{}); steps != 3 || gone != 0 {
		t.Errorf("without a limit: %d rows gone in %d steps", gone, steps)
	}
	s.RankKeep = 3
	if steps, gone := pass(time.Time{}); steps != 3 || gone != 7*17 {
		t.Errorf("%d rows gone in %d steps, want %d in 3", gone, steps, 7*17)
	}
	for post, want := range map[string]string{"fb:post:1": "119:19 118:18 117:17 91:-1", "fb:post:2": "219:19 218:18 217:17 92:-1", "fb:post:7": "719:19 718:18 717:17"} {
		if got := ranked(t, s, post); got != want {
			t.Errorf("%s: %q, want %q", post, got, want)
		}
	}
	if _, gone := pass(time.Now().AddDate(0, 0, -35)); gone != 3*3 {
		t.Errorf("%d rows of posts not counted for long are gone, want 9", gone)
	}
	if got := fmt.Sprint(lines(t, s, `SELECT DISTINCT post_id FROM analysis.comment_ranks WHERE score >= 0 ORDER BY 1`), ranked(t, s, "fb:post:1")); got !=
		"[fb:post:2 fb:post:4 fb:post:5 fb:post:6]91:-1" {
		t.Errorf("left: %s", got)
	}

	// A comment whose counts are being written is left out, and waits for
	// nobody.
	fill()
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE analysis.comment_ranks SET score = 50 WHERE content_id = 'fb:comment:205'`); err != nil {
		t.Fatal(err)
	}
	if _, gone := pass(time.Time{}); gone != 7*17-1 {
		t.Errorf("%d rows gone beside one in use, want %d", gone, 7*17-1)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := ranked(t, s, "fb:post:2"); got != "205:50 219:19 218:18 217:17 92:-1" {
		t.Errorf("then: %q", got)
	}
}

// TestLeftWithoutRank: a comment that was read and has left without a row in
// the ranking climbs to the top: it isn't fetched to be read a second time.
func TestLeftWithoutRank(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	s.CommentShare, s.CommentTop, s.AudienceEdges, s.AudienceKeepDays, s.ReadGoes, s.HoldsGo = 1, 2, true, 35, true, true
	s.RankKeep, s.RankMin = 3, 1
	at := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	with := counted(comment("fb:comment:1", "شبكة ضعيفة", at, "fb:account:9"), 0)
	with.AuthorID = "fb:account:9"
	without := counted(comment("fb:comment:2", "بلا كاتب", at, ""), 0)
	without.AuthorKey = nil
	for _, it := range []*core.Item{with, without} {
		it.Version = at.UnixMicro()
		if _, err := s.Ingest(ctx, []*core.Item{it}, plan); err != nil {
			t.Fatal(err)
		}
		write(t, s, it, core.Result{})
	}
	if n := leave(t, s); n != 2 {
		t.Fatalf("%d left, want 2", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.comment_ranks`); n != 0 {
		t.Fatalf("%d rows for comments without a like", n)
	}
	var cs []core.CommentCounts
	for i, id := range []string{"fb:comment:1", "fb:comment:2", "fb:comment:3"} { // the third never came
		cs = append(cs, core.CommentCounts{ContentID: id, PostID: "fb:post:1", Platform: "facebook", Score: int64(20 - i), ObservedAt: at.Add(time.Hour)})
	}
	if _, err := s.UpsertCommentCounts(ctx, cs); err != nil {
		t.Fatal(err)
	}
	if run, err := s.RankComments(ctx, 3, 1, 100, plan); err != nil || run.Fetch != 1 {
		t.Errorf("ranked: %+v, %v, want one to fetch", run, err)
	}
	if got := fmt.Sprint(lines(t, s, `SELECT content_id FROM analysis.comment_fetches`),
		lines(t, s, `SELECT content_id FROM analysis.comment_ranks WHERE was_read ORDER BY 1`)); got != "[fb:comment:3] [fb:comment:1 fb:comment:2]" {
		t.Errorf("to fetch, read before: %s", got)
	}
}
