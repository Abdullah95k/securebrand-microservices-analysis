package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// sampleIDs gives n comment IDs of a platform in the 10% sample (in), or
// outside it.
func sampleIDs(code string, in bool, n int) []string {
	var out []string
	for i := 0; len(out) < n; i++ {
		if id := fmt.Sprintf("%s:comment:%d", code, i); core.InSample(id, 0.1) == in {
			out = append(out, id)
		}
	}
	return out
}

func oldPost(id string, at time.Time) *core.Item {
	it := comment(id, "منشور "+id, at, "h")
	it.Kind, it.ThreadID, it.ParentID = core.KindPost, "", ""
	return it
}

// historyPlan queues every item as history, comments outside the sample as
// naming a brand.
func historyPlan(it *core.Item) Plan {
	p := plan(it)
	p.Priority, p.Read = core.PriorityHistory, core.ReadBrand
	return p
}

func claimedIDs(cs []Claimed) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = c.Item.ContentID
	}
	return out
}

func freeAll(t *testing.T, s *Store) {
	t.Helper()
	if _, err := s.DB.Exec(context.Background(), `UPDATE analysis.analysis_queue SET lease_until = NULL, attempts = 0`); err != nil {
		t.Fatal(err)
	}
}

// TestClaimNewestFirst: with history.newest_first old items are claimed
// behind everything else as posts, then the sample's comments, then the
// others, then those without a place yet, each the newest published first
// with the platforms taking turns; without it, as they have waited.
func TestClaimNewestFirst(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	s.CommentShare, s.CommentTop = 0.1, 3
	now := time.Now().UTC().Truncate(time.Second)
	ago := func(days int) time.Time { return now.Add(-time.Duration(days) * 24 * time.Hour) }
	fbIn, fbOut := sampleIDs("fb", true, 2), sampleIDs("fb", false, 3)
	ttIn := sampleIDs("tt", true, 1)
	old := []*core.Item{
		comment(fbOut[0], "علامة", ago(5), "a"), comment(fbIn[0], "عينة", ago(50), "b"), comment(fbIn[1], "عينة", ago(6), "c"),
		comment(ttIn[0], "عينة", ago(30), "d"), comment(fbOut[2], "علامة", ago(4), "e"),
		oldPost("fb:post:1", ago(90)), oldPost("fb:post:2", ago(10)), oldPost("fb:post:3", ago(20)), oldPost("tt:post:1", ago(70)),
	}
	for i, it := range old { // queued one after the other, so waiting is not the same as publishing
		if _, err := s.Ingest(ctx, []*core.Item{it}, historyPlan); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET enqueued_at = now() - make_interval(hours => $2) WHERE content_id = $1`,
			it.ContentID, 20-i); err != nil {
			t.Fatal(err)
		}
	}
	// Queued before 00067, and a live one.
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET old_order = 0 WHERE content_id = $1`, fbOut[2]); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Ingest(ctx, []*core.Item{comment(fbOut[1], "مباشر", now, "l")}, func(it *core.Item) Plan {
		p := plan(it)
		p.Read = core.ReadBrand
		return p
	}); err != nil {
		t.Fatal(err)
	}
	claim := func(ctx context.Context, limit int) []string {
		t.Helper()
		cs, err := s.ClaimShared(ctx, core.LaneBatch, core.RouteComment, limit, time.Minute, 48*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return claimedIDs(cs)
	}
	waited := []string{fbOut[1]}
	for _, it := range old {
		waited = append(waited, it.ContentID)
	}
	if got := claim(ctx, 100); !slices.Equal(got, waited) {
		t.Fatalf("switch off: claimed %v, want the live one and then as they waited %v", got, waited)
	}
	freeAll(t, s)

	s.NewestFirst = true
	want := []string{fbOut[1], // live
		"fb:post:2", "tt:post:1", "fb:post:3", "fb:post:1",
		fbIn[1], ttIn[0], fbIn[0],
		fbOut[0],
		fbOut[2]}
	if got := claim(ctx, 100); !slices.Equal(got, want) {
		t.Fatalf("claimed\n %v, want\n %v", got, want)
	}
	freeAll(t, s)
	for i := 0; i < len(want); i += 3 {
		if got := claim(ctx, 3); !slices.Equal(got, want[i:min(i+3, len(want))]) {
			t.Fatalf("round %d claimed %v, want %v", i/3+1, got, want[i:min(i+3, len(want))])
		}
	}
	if got := claim(ctx, 3); len(got) != 0 {
		t.Fatalf("all claimed, and yet %v", got)
	}
	freeAll(t, s)
	for _, c := range []context.Context{NoHistory(ctx), LiveOnly(ctx)} {
		if got := claim(c, 100); !slices.Equal(got, want[:1]) {
			t.Fatalf("without history: claimed %v", got)
		}
		freeAll(t, s)
	}
	// With first_within, everything published in it comes before the rest.
	s.OldFirst = 45 * 24 * time.Hour
	first := []string{fbOut[1],
		"fb:post:2", "fb:post:3", fbIn[1], ttIn[0], fbOut[0],
		"tt:post:1", "fb:post:1", fbIn[0],
		fbOut[2]}
	if got := claim(ctx, 100); !slices.Equal(got, first) {
		t.Fatalf("the last 45 days first: claimed\n %v, want\n %v", got, first)
	}
	freeAll(t, s)
	cs, err := s.ClaimShared(ctx, core.LaneBatch, core.RouteComment, 100, time.Minute, 0)
	if err != nil || len(cs) != len(first) {
		t.Fatalf("claimed %d (%v)", len(cs), err)
	}
	for i, want := range []int{0, 1, 1, 2, 2, 3, 4, 4, 5, 3} {
		if cs[i].Old != want {
			t.Errorf("%s: place %d, want %d", cs[i].Item.ContentID, cs[i].Old, want)
		}
	}
	freeAll(t, s)
	w, err := s.OldWaiting(ctx, strings.ToUpper)
	if err != nil || w["FB"] != (OldWaiting{3, 2, 1, 1, 5}) || w["TT"] != (OldWaiting{1, 1, 0, 0, 1}) {
		t.Fatalf("waiting %+v (%v)", w, err)
	}
	s.OldFirst = 0
	// The claim says each one's place, for the order of the requests.
	cs, err = s.ClaimShared(ctx, core.LaneBatch, core.RouteComment, 100, time.Minute, 0)
	if err != nil || len(cs) != len(want) {
		t.Fatalf("claimed %d (%v)", len(cs), err)
	}
	places := []int{0, 1, 1, 1, 1, 2, 2, 2, 3, 3}
	for i, c := range cs {
		if c.Old != places[i] {
			t.Errorf("%s: place %d, want %d", c.Item.ContentID, c.Old, places[i])
		}
	}
}

// TestTopUpKeepsTheOldOrder: a thread's old comments join a round only once
// it has come to their place; without the switch they all do.
func TestTopUpKeepsTheOldOrder(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	s.CommentShare, s.CommentTop, s.NewestFirst = 0.1, 3, true
	at := time.Now().UTC().Add(-10 * 24 * time.Hour).Truncate(time.Second)
	in, out := sampleIDs("fb", true, 1), sampleIDs("fb", false, 2)
	if _, err := s.Ingest(ctx, []*core.Item{comment(in[0], "عينة", at, "a"), comment(out[0], "علامة", at, "b"),
		comment(out[1], "علامة", at, "c")}, historyPlan); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET old_order = 0 WHERE content_id = $1`, out[1]); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		newest bool
		old    int
		want   int
	}{{true, 0, 0}, {true, core.OldPost, 0}, {true, core.OldSample, 1}, {true, core.OldComment, 2}, {false, 0, 3}} {
		s.NewestFirst = tc.newest
		cs, err := s.ClaimThreads(ctx, core.LaneBatch, core.RouteComment, []string{"fb:post:1"}, []int{10}, 10, time.Minute, tc.old)
		if err != nil || len(cs) != tc.want {
			t.Fatalf("newest first %v, come to %d: topped up with %v (%v), want %d", tc.newest, tc.old, claimedIDs(cs), err, tc.want)
		}
		freeAll(t, s)
	}
}

// TestTopUpNewestPosts: a page's other old posts join a round the newest
// published first, however long they have waited.
func TestTopUpNewestPosts(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	s.NewestFirst = true
	now := time.Now().UTC().Truncate(time.Second)
	for i, days := range []int{90, 10, 50, 20} { // the oldest came first
		if _, err := s.Ingest(ctx, []*core.Item{oldPost(fmt.Sprintf("fb:post:%d", days), now.Add(-time.Duration(days)*24*time.Hour))}, historyPlan); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET enqueued_at = now() - make_interval(hours => $2) WHERE content_id = $1`,
			fmt.Sprintf("fb:post:%d", days), 9-i); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		newest bool
		first  int // days
		room   int
		want   []string
	}{{true, 0, 2, []string{"fb:post:10", "fb:post:20"}}, {false, 0, 2, []string{"fb:post:10", "fb:post:90"}},
		{true, 15, 4, []string{"fb:post:10"}}, {true, 60, 4, []string{"fb:post:10", "fb:post:20", "fb:post:50"}}} {
		s.NewestFirst, s.OldFirst = tc.newest, time.Duration(tc.first)*24*time.Hour
		cs, err := s.ClaimPages(ctx, core.LaneBatch, core.RouteComment, []string{"fb:page:1"}, []int{tc.room}, 10, time.Minute, core.OldPost)
		if err != nil {
			t.Fatal(err)
		}
		got := claimedIDs(cs)
		slices.Sort(got)
		if !slices.Equal(got, tc.want) {
			t.Errorf("newest first %v, the last %d days first: topped up with %v, want %v", tc.newest, tc.first, got, tc.want)
		}
		freeAll(t, s)
	}
}

// TestBackfillOldOrder: the old entries queued before 00067 get their place,
// a pass at a time; new entries and places already given stay.
func TestBackfillOldOrder(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	s.CommentShare, s.CommentTop = 0.1, 3
	at := time.Now().UTC().Add(-10 * 24 * time.Hour).Truncate(time.Second)
	in, out := sampleIDs("fb", true, 3), sampleIDs("fb", false, 3)
	items := []*core.Item{oldPost("fb:post:1", at), oldPost("fb:post:2", at)}
	for _, id := range append(slices.Clone(in), out...) {
		items = append(items, comment(id, "نص", at, "h"))
	}
	if _, err := s.Ingest(ctx, items, historyPlan); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET old_order = 0`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET priority = 1 WHERE content_id = 'fb:post:2'`); err != nil {
		t.Fatal(err)
	}
	passes := 0
	for done := false; !done; passes++ {
		var err error
		if done, err = s.BackfillOldOrderPass(ctx, 3); err != nil || passes > 5 {
			t.Fatalf("pass %d: %v", passes, err)
		}
	}
	if passes != 3 {
		t.Errorf("%d passes for 7 entries, 3 a pass", passes)
	}
	for _, it := range items {
		want := core.OldOrder(it.ContentID, 0.1)
		if it.ContentID == "fb:post:2" {
			want = core.OldUnknown // not history: it needs none
		}
		if got := count(t, s, `SELECT old_order FROM analysis.analysis_queue WHERE content_id = $1`, it.ContentID); got != want {
			t.Errorf("%s: place %d, want %d", it.ContentID, got, want)
		}
	}
	b, err := s.Backfills(ctx)
	if err != nil || len(b) != 1 || b[0].Name != BackfillOldOrder || b[0].Scanned != 7 || b[0].Updated != 7 || b[0].FinishedAt.IsZero() {
		t.Fatalf("backfills %+v (%v)", b, err)
	}
	if done, err := s.BackfillOldOrderPass(ctx, 3); err != nil || !done {
		t.Fatalf("a finished backfill: done %v (%v)", done, err)
	}
}

// TestEmbedsNewBeforeOld: items read as history are marked old in the
// embeddings' queue and claimed after the new ones, the newest published
// first, or not at all with skip_old, where they stay. The same text
// analysed again keeps the mark; another text loses it, since a vector the
// item may have is of the text before.
func TestEmbedsNewBeforeOld(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	s.EmbedEnabled, s.HistoryAfter = true, 72*time.Hour
	now := time.Now().UTC().Truncate(time.Second)
	analyse := func(id, text string, age time.Duration, priority int, route string) {
		t.Helper()
		it := comment(id, text, now.Add(-age), "h")
		if _, err := s.Ingest(ctx, []*core.Item{it}, func(it *core.Item) Plan {
			p := plan(it)
			p.Priority = priority
			return p
		}); err != nil {
			t.Fatal(err)
		}
		st, err := s.WriteResults(ctx, []ItemResult{{Item: *it, Route: route, InputHash: it.InputHash(),
			Result: core.Result{Sentiment: "neutral"}, Prov: core.Provenance{Provider: "p", Model: "m-" + route, AnalyzedAt: now}}}, RequestOutcome{})
		if err != nil || st.Written != 1 {
			t.Fatalf("%s: %+v (%v)", id, st, err)
		}
	}
	const day = 24 * time.Hour
	analyse("fb:comment:old1", "قديم", 40*day, core.PriorityHistory, core.RouteComment)
	analyse("fb:comment:old2", "قديم", 10*day, core.PriorityHistory, core.RouteComment)
	analyse("fb:comment:new1", "جديد", time.Hour, core.PriorityNormal, core.RouteComment)
	analyse("fb:comment:new2", "جديد", 2*time.Hour, core.PriorityBackground, core.RouteComment)
	claim := func(limit int, skip bool) []string {
		t.Helper()
		js, err := s.ClaimEmbeds(ctx, limit, time.Minute, skip)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, j := range js {
			out = append(out, j.ContentID[len("fb:comment:"):])
		}
		slices.Sort(out)
		if _, err := s.DB.Exec(ctx, `UPDATE analysis.embed_queue SET lease_until = NULL`); err != nil {
			t.Fatal(err)
		}
		return out
	}
	queue := func(fresh, old int64) {
		t.Helper()
		if n, o, err := s.EmbedQueue(ctx); err != nil || n != fresh || o != old {
			t.Fatalf("waiting %d new and %d old (%v), want %d and %d", n, o, err, fresh, old)
		}
	}
	queue(2, 2)
	for _, tc := range []struct {
		limit int
		skip  bool
		want  []string
	}{{2, false, []string{"new1", "new2"}}, {3, false, []string{"new1", "new2", "old2"}}, {9, false, []string{"new1", "new2", "old1", "old2"}},
		{9, true, []string{"new1", "new2"}}} {
		if got := claim(tc.limit, tc.skip); !slices.Equal(got, tc.want) {
			t.Errorf("limit %d, skip_old %v: claimed %v, want %v", tc.limit, tc.skip, got, tc.want)
		}
	}
	queue(2, 2) // the ones left out stay
	// The bigger model reads an old one again, the same text: still old.
	if _, err := s.Enqueue(ctx, []core.Item{*comment("fb:comment:old1", "قديم", now.Add(-40*day), "h")}, core.RouteEscalation, core.LaneBatch,
		core.PriorityBackground, "escalation"); err != nil {
		t.Fatal(err)
	}
	it := comment("fb:comment:old1", "قديم", now.Add(-40*day), "h")
	if st, err := s.WriteResults(ctx, []ItemResult{{Item: *it, Route: core.RouteEscalation, InputHash: it.InputHash(),
		Result: core.Result{Sentiment: "neutral"}, Prov: core.Provenance{Provider: "p", Model: "big", AnalyzedAt: now}}}, RequestOutcome{}); err != nil || st.Written != 1 {
		t.Fatalf("escalation: %+v (%v)", st, err)
	}
	queue(2, 2)
	// Its text changed: embedded with the new ones, skip_old or not.
	analyse("fb:comment:old1", "نص آخر", 40*day, core.PriorityHistory, core.RouteComment)
	queue(3, 1)
}

// TestEmbedsPostsOnly: with embed.skip_comments no comment is queued, claimed
// or counted; those that waited already stay and go on once it is off, and
// the posts are found by indexes of their own.
func TestEmbedsPostsOnly(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	s.EmbedEnabled, s.HistoryAfter = true, 72*time.Hour
	now := time.Now().UTC().Truncate(time.Second)
	analyse := func(id string, kind string, age time.Duration, priority int) {
		t.Helper()
		it := comment(id, "نص "+id, now.Add(-age), "h")
		it.Kind = kind
		if _, err := s.Ingest(ctx, []*core.Item{it}, func(it *core.Item) Plan {
			p := plan(it)
			p.Priority = priority
			return p
		}); err != nil {
			t.Fatal(err)
		}
		if st, err := s.WriteResults(ctx, []ItemResult{{Item: *it, Route: core.RouteComment, InputHash: it.InputHash(),
			Result: core.Result{Sentiment: "neutral"}, Prov: core.Provenance{Provider: "p", Model: "m", AnalyzedAt: now}}}, RequestOutcome{}); err != nil || st.Written != 1 {
			t.Fatalf("%s: %+v (%v)", id, st, err)
		}
	}
	const day = 24 * time.Hour
	analyse("fb:comment:before", core.KindComment, time.Hour, core.PriorityNormal)
	analyse("fb:comment:before_old", core.KindReply, 40*day, core.PriorityHistory)
	s.EmbedSkipComments = true
	analyse("fb:comment:since", core.KindComment, time.Hour, core.PriorityNormal)
	analyse("fb:post:new", core.KindPost, time.Hour, core.PriorityNormal)
	analyse("fb:post:old", core.KindPost, 40*day, core.PriorityHistory)
	check := func(fresh, old int64, want ...string) {
		t.Helper()
		if n, o, err := s.EmbedQueue(ctx); err != nil || n != fresh || o != old {
			t.Errorf("skip_comments %v: waiting %d new and %d old (%v), want %d and %d", s.EmbedSkipComments, n, o, err, fresh, old)
		}
		js, err := s.ClaimEmbeds(ctx, 9, time.Minute, false)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, j := range js {
			got = append(got, j.ContentID)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("skip_comments %v: claimed %v, want %v", s.EmbedSkipComments, got, want)
		}
		if _, err := s.DB.Exec(ctx, `UPDATE analysis.embed_queue SET lease_until = NULL`); err != nil {
			t.Fatal(err)
		}
	}
	check(1, 1, "fb:post:new", "fb:post:old")
	s.EmbedSkipComments = false
	check(2, 2, "fb:comment:before", "fb:comment:before_old", "fb:post:new", "fb:post:old")

	// Behind many comments, the posts are found without reading those.
	s.EmbedSkipComments = true
	for _, q := range []string{
		`INSERT INTO analysis.embed_queue (content_id, created_at, old) SELECT 'tt:comment:' || n, now(), n % 2 = 0 FROM generate_series(1, 20000) n`,
		`ANALYZE analysis.embed_queue`,
	} {
		if _, err := s.DB.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	for index, q := range map[string]string{
		"embed_queue_new_posts_idx": `NOT old` + s.embedKinds() + ` ORDER BY enqueued_at LIMIT 32`,
		"embed_queue_old_posts_idx": `old` + s.embedKinds() + ` ORDER BY created_at DESC LIMIT 32`,
	} {
		rows, err := s.DB.Query(ctx, `EXPLAIN SELECT content_id FROM analysis.embed_queue WHERE `+q)
		if err != nil {
			t.Fatal(err)
		}
		lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		if plan := strings.Join(lines, "\n"); !strings.Contains(plan, index) {
			t.Errorf("not by %s:\n%s", index, plan)
		}
	}
}

// TestOldItemsMigration: 00067 marks the embeddings waiting for items that
// were old when they were queued, and gives no waiting entry a place.
func TestOldItemsMigration(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	migrateTo(t, s, 66)
	for _, q := range []string{
		`INSERT INTO analysis.embed_queue (content_id, created_at, enqueued_at) VALUES
			('old', now() - interval '40 days', now() - interval '1 day'), ('new', now() - interval '3 days', now() - interval '1 day')`,
		`INSERT INTO analysis.analysis_queue (content_id, route, created_at, lane, priority, reason) VALUES
			('fb:post:1', 'post', now() - interval '40 days', 'batch', 3, 'new')`,
	} {
		if _, err := s.DB.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	migrateTo(t, s, 67)
	if n := count(t, s, `SELECT count(*) FROM analysis.embed_queue WHERE old = (content_id = 'old')`); n != 2 {
		t.Error("the embeddings' queue is marked wrong")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.analysis_queue WHERE old_order = 0`); n != 1 {
		t.Error("the waiting entry got a place")
	}
	if n := count(t, s, `SELECT count(*) FROM pg_index WHERE NOT indisvalid`); n != 0 {
		t.Errorf("%d invalid indexes", n)
	}
}

// TestClaimOldStep: a round of the line for old text takes one step of the
// order alone, and its top-ups nothing but old items, though a new post of the
// same page waits too.
func TestClaimOldStep(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	s.NewestFirst, s.OldFirst = true, 30*24*time.Hour
	now := time.Now().UTC().Truncate(time.Second)
	for _, days := range []int{10, 20, 90} {
		if _, err := s.Ingest(ctx, []*core.Item{oldPost(fmt.Sprintf("fb:post:%d", days), now.Add(-time.Duration(days)*24*time.Hour))}, historyPlan); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Ingest(ctx, []*core.Item{oldPost("fb:post:new", now)}, historyPlan); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET priority = $1 WHERE content_id = 'fb:post:new'`, core.PriorityNormal); err != nil {
		t.Fatal(err)
	}
	for step, want := range map[int][]string{1: {"fb:post:10", "fb:post:20"}, 2: nil, 4: {"fb:post:90"}, OldSteps: nil} {
		_, cs, err := s.ClaimOldStep(ctx, core.RouteComment, step, 10, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		got := claimedIDs(cs)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("step %d: %v, want %v", step, got, want)
		}
		freeAll(t, s)
	}
	only, _, err := s.ClaimOldStep(ctx, core.RouteComment, 1, 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := s.ClaimPages(only, core.LaneBatch, core.RouteComment, []string{"fb:page:1"}, []int{10}, 10, time.Minute, core.OldPost)
	if got := claimedIDs(cs); err != nil || !slices.Equal(got, []string{"fb:post:20"}) {
		t.Fatalf("topped up with %v (%v), want the other old post of the month alone", got, err)
	}
}
