package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// outOfSample returns n content IDs with the prefix that the share leaves
// out, and one it takes.
func outOfSample(prefix string, share float64, n int) (out []string, in string) {
	for i := 0; len(out) < n || in == ""; i++ {
		id := fmt.Sprintf("%s%d", prefix, i)
		if core.InSample(id, share) {
			if in == "" {
				in = id
			}
		} else if len(out) < n {
			out = append(out, id)
		}
	}
	return out, in
}

func counted(it *core.Item, score int64) *core.Item {
	it.Counted, it.Score = true, score
	return it
}

// TestCommentReading (owner D-093): a brand comment and the sample are
// read at once (the sample behind, at background priority); any other
// comment is held with its counts. The ranking job reads the held ones
// among their post's top comments (score at least 1), raises a waiting
// sample comment there to top, and reads a held comment again ranked
// when its counts climb, from content.metrics.v1. A deleted held comment
// is never read; an erased author's held comments go.
func TestCommentReading(t *testing.T) { bothHolds(t, testCommentReading) }

func testCommentReading(t *testing.T, s *Store) {
	ctx := context.Background()
	s.CommentShare, s.CommentTop = 0.10, 3
	s.ShortHolds = true
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	readPlan := func(it *core.Item) Plan {
		p := plan(it)
		if it.Text == "زين العراق" {
			p.Read = core.ReadBrand
		}
		return p
	}

	ids, sampleID := outOfSample("fb:comment:r", 0.10, 7)
	var items []*core.Item
	// Held: scores 0..5 (ids[0..5]); ids[6] is the brand comment, score 0.
	for i := range 6 {
		items = append(items, counted(comment(ids[i], fmt.Sprintf("تعليق %d", i), at, fmt.Sprintf("u%d", i)), int64(i)))
	}
	items = append(items, counted(comment(ids[6], "زين العراق", at, "u6"), 0))
	items = append(items, counted(comment(sampleID, "تعليق في العينة", at, "u7"), 100))
	st, err := s.Ingest(ctx, items, readPlan)
	if err != nil {
		t.Fatal(err)
	}
	if st.New != 2 || st.NotSampled != 6 || st.Reads[core.ReadBrand] != 1 || st.Reads[core.ReadSample] != 1 {
		t.Fatalf("ingest %+v: want the brand and sample comments new, 6 held", st)
	}
	reason := func(id string) string {
		t.Helper()
		var r *string
		if err := s.DB.QueryRow(ctx, `SELECT read_reason FROM analysis.content_items WHERE content_id = $1`, id).Scan(&r); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if r == nil {
			return ""
		}
		return *r
	}
	priority := func(id string) int {
		return count(t, s, `SELECT priority FROM analysis.analysis_queue WHERE content_id = $1`, id)
	}
	if reason(ids[6]) != core.ReadBrand || priority(ids[6]) != core.PriorityNormal {
		t.Fatalf("brand comment: %q at priority %d", reason(ids[6]), priority(ids[6]))
	}
	if reason(sampleID) != core.ReadSample || priority(sampleID) != core.PriorityBackground {
		t.Fatalf("sample comment: %q at priority %d, want background", reason(sampleID), priority(sampleID))
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.comment_holds WHERE status = 'visible' AND read_at IS NULL`); n != 6 {
		t.Fatalf("%d held, want 6", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.comment_ranks WHERE post_id = 'fb:post:1'`); n != 8 {
		t.Fatalf("%d ranked, want 8", n)
	}
	var brand, sample, held int
	if err := s.DB.QueryRow(ctx, `SELECT read_brand, read_sample, held FROM analysis.comment_sample_daily WHERE platform = 'facebook'`).
		Scan(&brand, &sample, &held); err != nil || brand != 1 || sample != 1 || held != 6 {
		t.Fatalf("daily counts: brand %d, sample %d, held %d (%v)", brand, sample, held, err)
	}

	// A held comment deleted: never read, whatever its counts.
	gone := &core.Item{ContentID: ids[4], Platform: "facebook", Kind: core.KindComment, ThreadID: "fb:post:1",
		CreatedAt: at, ObservedAt: at.Add(time.Minute), Status: core.StatusDeleted}
	if _, err := s.Ingest(ctx, []*core.Item{gone}, readPlan); err != nil {
		t.Fatal(err)
	}

	// Top 3: the sample comment (100), ids[5] (5), and ids[4] (4) deleted,
	// so ids[3] (3) is read as top; the sample comment, still waiting,
	// moves up.
	run, err := s.RankComments(ctx, 3, 1, 100, readPlan)
	if err != nil {
		t.Fatal(err)
	}
	if run.Posts != 1 || run.Read["facebook"][core.ReadTop] != 2 || run.Raised != 1 {
		t.Fatalf("rank %+v: want 1 post, 2 read as top, the sample raised", run)
	}
	for _, id := range []string{ids[5], ids[3], sampleID} {
		if reason(id) != core.ReadTop || priority(id) != core.PriorityNormal {
			t.Fatalf("%s: %q at priority %d, want top at normal", id, reason(id), priority(id))
		}
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.content_items WHERE content_id = $1`, ids[4]); n != 0 {
		t.Fatal("a deleted held comment was read")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.comment_holds WHERE read_at IS NOT NULL`); n != 2 {
		t.Fatalf("%d holds marked read, want 2", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.comment_rank_todo`); n != 0 {
		t.Fatalf("%d posts left on the work list", n)
	}

	// ids[1] climbs to 50 on content.metrics.v1: read as top. An older
	// observation of ids[2] changes nothing. ids[0] (score 0) is never
	// loud.
	n, err := s.UpsertCommentCounts(ctx, []core.CommentCounts{
		{ContentID: ids[1], PostID: "fb:post:1", Platform: "facebook", Score: 50, ObservedAt: at.Add(time.Hour)},
		{ContentID: ids[2], PostID: "fb:post:1", Platform: "facebook", Score: 900, ObservedAt: at.Add(-time.Hour)},
	})
	if err != nil || n != 2 {
		t.Fatalf("counts: %d %v", n, err)
	}
	if run, err = s.RankComments(ctx, 3, 1, 100, readPlan); err != nil {
		t.Fatal(err)
	}
	if run.Read["facebook"][core.ReadTop] != 1 || reason(ids[1]) != core.ReadTop {
		t.Fatalf("rank after counts %+v: want ids[1] read as top", run)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.content_items WHERE content_id = ANY($1)`, []string{ids[0], ids[2]}); n != 0 {
		t.Fatal("a comment outside the top, or with no likes or replies, was read")
	}
	// Unchanged counts again: the post isn't ranked again.
	if _, err := s.UpsertCommentCounts(ctx, []core.CommentCounts{
		{ContentID: ids[1], PostID: "fb:post:1", Platform: "facebook", Score: 50, ObservedAt: at.Add(2 * time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.comment_rank_todo`); n != 0 {
		t.Fatalf("unchanged counts put the post on the work list (%d)", n)
	}

	// An fb.erasure.v1 request for its author is only recorded (owner
	// D-098): the held comment and its counts stay.
	if _, err := s.Erase(ctx, core.Erasure{RequestID: "e-hold", Subject: "author", AuthorKey: []byte("u0")}, "analysis"); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.comment_holds WHERE content_id = $1`, ids[0]); n != 1 {
		t.Fatal("an fb.erasure.v1 request deleted a held comment")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.comment_ranks WHERE content_id = $1`, ids[0]); n != 1 {
		t.Fatal("an fb.erasure.v1 request deleted comment counts")
	}
}

// TestCommentReadingOff: with always_top 0 nothing is held or ranked, as
// before D-093.
func TestCommentReadingOff(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	s.CommentShare = 0.10
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	ids, _ := outOfSample("fb:comment:off", 0.10, 3)
	var items []*core.Item
	for i, id := range ids {
		items = append(items, counted(comment(id, "تعليق", at, fmt.Sprintf("o%d", i)), 10))
	}
	st, err := s.Ingest(ctx, items, plan)
	if err != nil || st.NotSampled != 3 {
		t.Fatalf("%+v %v", st, err)
	}
	for _, q := range []string{`SELECT count(*) FROM analysis.comment_holds`, `SELECT count(*) FROM analysis.comment_ranks`,
		`SELECT count(*) FROM analysis.comment_rank_todo`} {
		if n := count(t, s, q); n != 0 {
			t.Fatalf("%s: %d", q, n)
		}
	}
	if n, err := s.UpsertCommentCounts(ctx, []core.CommentCounts{{ContentID: ids[0], PostID: "fb:post:1", Score: 5, ObservedAt: at}}); err != nil || n != 0 {
		t.Fatalf("counts kept while off: %d %v", n, err)
	}
}

// TestClaimLiveOnly: past the sample's share of the day's cap a claim
// takes no background entry (the sample and backfill wait).
func TestClaimLiveOnly(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	background := func(it *core.Item) Plan {
		p := plan(it)
		if it.ContentID == "fb:comment:bg" {
			p.Priority = core.PriorityBackground
		}
		return p
	}
	if _, err := s.Ingest(ctx, []*core.Item{comment("fb:comment:bg", "خلفية", at, "b1"), comment("fb:comment:live", "مباشر", at, "b2")}, background); err != nil {
		t.Fatal(err)
	}
	cs, err := s.Claim(LiveOnly(ctx), core.LaneBatch, core.RouteComment, 10, time.Minute, 0)
	if err != nil || len(cs) != 1 || cs[0].Item.ContentID != "fb:comment:live" {
		t.Fatalf("live-only claim: %d %v", len(cs), err)
	}
	more, err := s.ClaimThreads(LiveOnly(ctx), core.LaneBatch, core.RouteComment, []string{"fb:post:1"}, []int{10}, 10, time.Minute, 0)
	if err != nil || len(more) != 0 {
		t.Fatalf("live-only top-up took %d (%v)", len(more), err)
	}
	cs, err = s.Claim(ctx, core.LaneBatch, core.RouteComment, 10, time.Minute, 0)
	if err != nil || len(cs) != 1 || cs[0].Item.ContentID != "fb:comment:bg" {
		t.Fatalf("plain claim: %d %v", len(cs), err)
	}
}

// TestCommentsLeftOut: with no room in the queue (Plan.NoRoom) a comment of
// the sample is held unread and counted once; a brand comment is queued as
// ever. Left out, it is read when it reaches its post's top, or when it
// comes again with room, and then no longer counts.
func TestCommentsLeftOut(t *testing.T) { bothHolds(t, testCommentsLeftOut) }

func testCommentsLeftOut(t *testing.T, s *Store) {
	ctx := context.Background()
	s.CommentShare, s.CommentTop = 0.10, 1
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	room := false
	noRoom := func(it *core.Item) Plan {
		p := plan(it)
		p.NoRoom = !room
		if it.Text == "زين العراق" {
			p.Read = core.ReadBrand
		}
		return p
	}
	out, first := outOfSample("fb:comment:l", 0.10, 1)
	_, second := outOfSample("fb:comment:m", 0.10, 0)
	_, brand := outOfSample("fb:comment:n", 0.10, 0)
	send := func(id, text string, score int64) IngestStats {
		t.Helper()
		st, err := s.Ingest(ctx, []*core.Item{counted(comment(id, text, at, "u"+id), score)}, noRoom)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	leftOut := func(want int64) {
		t.Helper()
		n, err := s.CommentsLeftOut(ctx)
		if err != nil || n["facebook"] != want {
			t.Fatalf("left out %v (%v), want %d", n, err, want)
		}
	}
	for _, id := range []string{first, second, second} { // the second sent twice
		if st := send(id, "تعليق عادي", 0); st.New != 0 || st.NotSampled != 1 || st.LeftOut != 1 {
			t.Fatalf("no room: %+v, want it held and left out", st)
		}
	}
	if st := send(out[0], "تعليق اخر", 0); st.NotSampled != 1 || st.LeftOut != 0 {
		t.Fatalf("outside the sample: %+v, want it held, not left out", st)
	}
	if st := send(brand, "زين العراق", 0); st.New != 1 || st.Reads[core.ReadBrand] != 1 {
		t.Fatalf("brand comment with no room: %+v, want it read", st)
	}
	leftOut(2)

	// The first climbs to its post's top: read.
	if _, err := s.UpsertCommentCounts(ctx, []core.CommentCounts{{ContentID: first, PostID: "fb:post:1", Platform: "facebook",
		Score: 9, ObservedAt: at.Add(time.Minute)}}); err != nil {
		t.Fatal(err)
	}
	run, err := s.RankComments(ctx, 1, 1, 10, noRoom)
	if err != nil || run.Read["facebook"][core.ReadTop] != 1 {
		t.Fatalf("rank %+v (%v), want the first read as top", run, err)
	}
	leftOut(1)

	// The second comes again with room: read by the sample.
	room = true
	if st := send(second, "تعليق عادي", 0); st.New != 1 || st.Reads[core.ReadSample] != 1 {
		t.Fatalf("with room: %+v, want it read by the sample", st)
	}
	leftOut(0)
}

// analysis.backpressure.hold_old_top: while the queue has no room, a held
// comment that is history stays held although it is among its post's top ones.
// Its post waits on a list of its own and is ranked again once there is room.
// New comments, and those naming a brand, are read as ever; nothing goes.
func TestOldTopsWait(t *testing.T) { bothHolds(t, testOldTopsWait) }

func testOldTopsWait(t *testing.T, s *Store) {
	ctx := context.Background()
	s.CommentShare, s.CommentTop = 0.10, 3
	full := true
	s.OldTopsWait = func(context.Context) bool { return full }
	now := time.Now().UTC().Truncate(time.Second)
	fresh, old := now.Add(-time.Hour), now.AddDate(0, 0, -30)
	planned := func(it *core.Item) Plan {
		p := plan(it)
		if now.Sub(it.CreatedAt) > 72*time.Hour {
			p.Priority = core.PriorityHistory
		}
		if it.Text == "زين العراق" {
			p.Read = core.ReadBrand
		}
		return p
	}
	ids, _ := outOfSample("fb:comment:w", 0.10, 3)
	isNew, isOld, brand := ids[0], ids[1], ids[2]
	on := func(id, text, post string, at time.Time) *core.Item {
		it := counted(comment(id, text, at, "u"+id), 5)
		it.ThreadID, it.ParentID = post, post
		return it
	}
	// The brand's comment is held first, its text then says nothing.
	for _, it := range []*core.Item{on(isNew, "تعليق جديد", "fb:post:1", fresh), on(isOld, "تعليق قديم", "fb:post:2", old), on(brand, "تعليق", "fb:post:3", old)} {
		if st, err := s.Ingest(ctx, []*core.Item{it}, planned); err != nil || st.NotSampled != 1 {
			t.Fatalf("held: %+v %v", st, err)
		}
	}
	read := func(id string) int {
		return count(t, s, `SELECT count(*) FROM analysis.content_items WHERE content_id = $1 AND read_reason = 'top'`, id)
	}
	lists := func(when string, todo, later int) {
		t.Helper()
		a, b := count(t, s, `SELECT count(*) FROM analysis.comment_rank_todo`), count(t, s, `SELECT count(*) FROM analysis.comment_rank_later`)
		if a != todo || b != later {
			t.Fatalf("%s: %d posts to rank and %d waiting, want %d and %d", when, a, b, todo, later)
		}
	}
	rank := func() RankRun {
		t.Helper()
		run, err := s.RankComments(ctx, 3, 1, 100, planned)
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	run := rank()
	if run.Posts != 3 || run.Waits["facebook"] != 2 || run.Read["facebook"][core.ReadTop] != 1 {
		t.Fatalf("no room: %+v, want one read and two waiting", run)
	}
	if read(isNew) != 1 || read(isOld) != 0 {
		t.Fatalf("no room: new read %d, old read %d", read(isNew), read(isOld))
	}
	lists("no room", 0, 2)
	if n, err := s.PostsLater(ctx); err != nil || n != 2 {
		t.Fatalf("%d posts counted as waiting (%v), want 2", n, err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.comment_holds WHERE status = 'visible' AND read_at IS NULL`); n != 2 {
		t.Fatalf("%d comments held, want both old ones", n)
	}
	// Counted anew, the post is ranked again: it still waits, once.
	counts := func(id, post string, score int64) {
		t.Helper()
		if _, err := s.UpsertCommentCounts(ctx, []core.CommentCounts{{ContentID: id, PostID: post, Platform: "facebook", Score: score, ObservedAt: now}}); err != nil {
			t.Fatal(err)
		}
	}
	counts(isOld, "fb:post:2", 9)
	if run := rank(); run.Posts != 1 || run.Waits["facebook"] != 1 {
		t.Fatalf("ranked again without room: %+v", run)
	}
	lists("ranked again", 0, 2)

	// One fetched from ClickHouse waits the same way, and leaves the list of
	// those to fetch; as part of the sample it doesn't.
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.comment_fetches (content_id) VALUES ('fb:comment:far')`); err != nil {
		t.Fatal(err)
	}
	far := on("fb:comment:far", "من الأرشيف", "fb:post:4", old)
	if got, err := s.ReadFetched(ctx, []*core.Item{far}, core.ReadTop, planned); err != nil || len(got) != 0 {
		t.Fatalf("fetched without room: %v %v", got, err)
	}
	lists("fetched", 0, 3)
	if n := count(t, s, `SELECT count(*) FROM analysis.comment_fetches`); n != 0 || read(far.ContentID) != 0 {
		t.Fatalf("fetched without room: %d to fetch, read %d", n, read(far.ContentID))
	}

	// One that names a brand by now is read whatever the room.
	if _, err := s.RankLater(ctx, 100); err != nil {
		t.Fatal(err)
	}
	lists("back", 3, 0)
	named := func(it *core.Item) Plan {
		p := planned(it)
		if it.ContentID == brand {
			p.Read = core.ReadBrand
		}
		return p
	}
	if run, err := s.RankComments(ctx, 3, 1, 100, named); err != nil || run.Waits["facebook"] != 1 || run.Read["facebook"][core.ReadBrand] != 1 {
		t.Fatalf("a brand's comment: %+v %v", run, err)
	}
	lists("a brand's comment read", 0, 1)

	// Room: the posts come back, a few at a time, and the old one is read,
	// behind everything.
	full = false
	if n, err := s.RankLater(ctx, 1); err != nil || n != 1 {
		t.Fatalf("back on the list: %d %v", n, err)
	}
	if run := rank(); len(run.Waits) != 0 || run.Read["facebook"][core.ReadTop] != 1 || read(isOld) != 1 {
		t.Fatalf("with room: %+v", run)
	}
	if p := count(t, s, `SELECT priority FROM analysis.analysis_queue WHERE content_id = $1`, isOld); p != core.PriorityHistory {
		t.Fatalf("read at priority %d, want history", p)
	}
	lists("with room", 0, 0)
	if n, err := s.RankLater(ctx, 100); err != nil || n != 0 {
		t.Fatalf("an empty list: %d %v", n, err)
	}
}

// PostsWaiting counts the posts in the queue, not the comments.
func TestPostsWaiting(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	post := func(id, thread string) *core.Item {
		return &core.Item{ContentID: id, Platform: "facebook", Kind: core.KindPost, SourceID: "fb:page:1", ThreadID: thread, CreatedAt: at, ObservedAt: at,
			Text: "منشور " + id, Status: core.StatusVisible}
	}
	items := []*core.Item{post("fb:post:1", "fb:post:1"), post("fb:post:2", ""), comment("fb:comment:1", "تعليق", at, "a"), comment("fb:comment:2", "تعليق", at, "b"),
		comment("fb:comment:3", "تعليق", at, "c")}
	if st, err := s.Ingest(ctx, items, plan); err != nil || st.New != 5 {
		t.Fatalf("%+v %v", st, err)
	}
	all, err := s.QueueDepth(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := s.PostsWaiting(ctx); err != nil || n != 2 || all != 5 {
		t.Fatalf("%d posts of %d waiting (%v), want 2 of 5", n, all, err)
	}
	// Their index answers it.
	var plan string
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `EXPLAIN SELECT count(*) FROM analysis.analysis_queue WHERE thread_id IS NULL OR thread_id = content_id`)
		if err != nil {
			return err
		}
		lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
		plan = strings.Join(lines, "\n")
		return err
	})
	if err != nil || !strings.Contains(plan, "analysis_queue_posts_idx") {
		t.Fatalf("not by the posts' index (%v):\n%s", err, plan)
	}
}
