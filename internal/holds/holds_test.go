package holds

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
)

// clickHouse stands in for the platform's.
type clickHouse struct {
	texts    map[string]archive.StoredTexts
	items    map[string]*core.Item
	readings map[string]archive.StoredReadings
	rows     uint64 // each ID asked for costs so many
	asked    int
	pages    int // of SampledComments
	windows  []archive.Window
}

func (c *clickHouse) cost(ids []string, w archive.Window, rows uint64, read *atomic.Uint64) error {
	c.asked += len(ids)
	c.windows = append(c.windows, w)
	n := c.rows * uint64(len(ids))
	read.Add(min(n, rows))
	if n > rows {
		return archive.ErrTooManyRows
	}
	return nil
}

func (c *clickHouse) CommentTexts(_ context.Context, ids []string, w archive.Window, rows uint64, read *atomic.Uint64) (map[string]archive.StoredTexts, error) {
	if err := c.cost(ids, w, rows, read); err != nil {
		return nil, err
	}
	out := map[string]archive.StoredTexts{}
	for _, id := range ids {
		if t, ok := c.texts[id]; ok {
			out[id] = t
		}
	}
	return out, nil
}

func (c *clickHouse) CommentsByID(_ context.Context, ids []string, w archive.Window, rows uint64, read *atomic.Uint64) (map[string]archive.StoredComment, error) {
	if err := c.cost(ids, w, rows, read); err != nil {
		return nil, err
	}
	out := map[string]archive.StoredComment{}
	for _, id := range ids {
		if it, ok := c.items[id]; ok {
			copied := *it
			out[id] = archive.NewStoredComment(&copied, it.Text)
		}
	}
	return out, nil
}

// SampledComments gives the IDs ClickHouse has the records of, all in one month.
func (c *clickHouse) SampledComments(_ context.Context, month time.Time, w archive.Window, platform, after string, share float64, n int, read *atomic.Uint64) ([]string, error) {
	read.Add(c.rows)
	var ids []string
	for id, it := range c.items {
		at := it.ObservedAt
		if core.PlatformCode(id) == platform && id > after && core.InSample(id, share) && at.Year() == month.Year() && at.Month() == month.Month() &&
			!at.Before(w.From) && at.Before(w.Until) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	c.pages++
	return ids[:min(n, len(ids))], nil
}

// SetComments gives the IDs of the records under the accounts and posts, all in
// one month; it reads as many rows as there are records after that ID.
func (c *clickHouse) SetComments(_ context.Context, month time.Time, w archive.Window, platform, after string, keys []string, n int, rows uint64, read *atomic.Uint64) ([]string, error) {
	var ids []string
	cost := uint64(0)
	for id, it := range c.items {
		at := it.ObservedAt
		if core.PlatformCode(id) != platform || id <= after || at.Year() != month.Year() || at.Month() != month.Month() {
			continue
		}
		cost += c.rows
		if (slices.Contains(keys, it.SourceID) || slices.Contains(keys, it.ThreadID)) && !at.Before(w.From) && at.Before(w.Until) && !it.CreatedAt.Before(w.From) {
			ids = append(ids, id)
		}
	}
	read.Add(min(cost, rows))
	if cost > rows {
		return nil, archive.ErrTooManyRows
	}
	slices.Sort(ids)
	c.pages++
	return ids[:min(n, len(ids))], nil
}

// bench is a store with its comments held in pieces, and a job whose clock the
// test sets. What is held before is in the first piece, the old list.
type bench struct {
	*testing.T
	s   *store.Store
	ch  *clickHouse
	job *Job
	at  time.Time // when the comments came
	now time.Time
}

func newBench(t *testing.T, before ...func(*bench)) *bench {
	db := testenv.Postgres(t)
	ctx := context.Background()
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	loc, err := time.LoadLocation("Asia/Baghdad")
	if err != nil {
		t.Fatal(err)
	}
	s := store.New(db, loc)
	s.CommentShare, s.CommentTop, s.ShortHolds = 0.000001, 1, true
	b := &bench{T: t, s: s, ch: &clickHouse{texts: map[string]archive.StoredTexts{}, items: map[string]*core.Item{},
		readings: map[string]archive.StoredReadings{}, rows: 1}}
	b.at = time.Now().UTC().Truncate(time.Second)
	b.now = b.at.Add(12 * time.Hour)
	b.job = &Job{Store: s, Keep: 6 * time.Hour, Rows: 1000, Plan: b.plan, Now: func() time.Time { return b.now },
		Open: func(context.Context) (Archive, error) { return b.ch, nil }}
	for _, f := range before {
		f(b)
	}
	if _, err := s.HoldPieces(ctx, b.at); err != nil {
		t.Fatal(err)
	}
	return b
}

func (b *bench) plan(*core.Item) store.Plan {
	return store.Plan{Route: core.RouteComment, Lane: core.LaneBatch, Priority: core.PriorityNormal}
}

func (b *bench) item(id, text string) *core.Item {
	return &core.Item{ContentID: id, Platform: "facebook", Kind: core.KindComment, SourceID: "fb:page:1", ThreadID: "fb:post:1", ParentID: "fb:post:1",
		AuthorID: "fb:account:" + id[len("fb:comment:"):], AuthorKey: []byte(id), CreatedAt: b.at, ObservedAt: b.at, Version: b.at.UnixMicro(),
		Text: text, Status: core.StatusVisible, Counted: true}
}

func (b *bench) ingest(items ...*core.Item) {
	b.Helper()
	if _, err := b.s.Ingest(context.Background(), items, b.plan); err != nil {
		b.Fatal(err)
	}
}

func (b *bench) run(f func(context.Context) error) {
	b.Helper()
	if err := f(context.Background()); err != nil {
		b.Fatal(err)
	}
}

func (b *bench) exec(q string, args ...any) {
	b.Helper()
	if _, err := b.s.DB.Exec(context.Background(), q, args...); err != nil {
		b.Fatal(err)
	}
}

// ids are the first column of a query, in order.
func (b *bench) ids(q string, args ...any) string {
	b.Helper()
	rows, err := b.s.DB.Query(context.Background(), q, args...)
	if err != nil {
		b.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v any
		if err := rows.Scan(&v); err != nil {
			b.Fatal(err)
		}
		out = append(out, fmt.Sprint(v))
	}
	if err := rows.Err(); err != nil {
		b.Fatal(err)
	}
	return fmt.Sprint(out)
}

func (b *bench) want(what, got, want string) {
	b.Helper()
	if got != want {
		b.Fatalf("%s: %s, want %s", what, got, want)
	}
}

const (
	heldIDs = `SELECT content_id FROM analysis.comment_holds ORDER BY 1`
	checks  = `SELECT concat_ws('/', comments, same, newer, other, missing, moved, coalesce(dropped, -1)) FROM analysis.comment_hold_pieces ORDER BY piece`
)

// TestCheckOnly: without drop each piece is looked up once and counted, and
// nothing goes.
func TestCheckOnly(t *testing.T) {
	b := newBench(t)
	for i, c := range []struct {
		text    string
		version int64
	}{{"واحد", 0}, {"غيره", 1}, {"غيره", 0}} { // the same, a newer record, another text
		it := b.item(fmt.Sprintf("fb:comment:%d", i), "واحد")
		b.ingest(it)
		b.ch.texts[it.ContentID] = archive.NewStoredTexts(it.Version+c.version, c.text)
	}
	b.ingest(b.item("fb:comment:3", "واحد")) // not there
	b.now = b.at.Add(3 * time.Hour)
	b.run(b.job.Check)
	b.want("before its time", b.ids(checks), "[]")

	b.now = b.at.Add(12 * time.Hour)
	b.run(b.job.Check)
	b.want("looked up", b.ids(checks), "[4/1/1/1/1/0/-1]")
	b.want("held", b.ids(heldIDs), "[fb:comment:0 fb:comment:1 fb:comment:2 fb:comment:3]")
	if w := b.ch.windows[0]; w.From.After(b.at) || !w.Until.After(b.now) {
		t.Fatalf("looked for in %v", w)
	}
	asked := b.ch.asked
	b.now = b.now.Add(24 * time.Hour)
	b.run(b.job.Check)
	if b.ch.asked != asked {
		t.Fatal("looked up again")
	}
}

// TestDrop: a piece goes once ClickHouse has it. What ClickHouse doesn't have
// stays, and so does what has to be remembered; a comment that is to be read
// later is fetched.
func TestDrop(t *testing.T) {
	b := newBench(t)
	b.job.Drop, b.s.HoldsGo = true, true
	b.s.AudienceEdges, b.s.AudienceKeepDays = true, 35
	ctx := context.Background()
	if err := b.s.EnsureFaces(ctx); errors.Is(err, store.ErrNoVector) {
		t.Skipf("no pgvector in the test database: %v", err)
	} else if err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		it := b.item(fmt.Sprintf("fb:comment:%d", i), fmt.Sprintf("تعليق %d", i))
		b.ingest(it)
		b.ch.texts[it.ContentID] = archive.NewStoredTexts(it.Version, it.Text)
		b.ch.items[it.ContentID] = it
	}
	delete(b.ch.texts, "fb:comment:4")
	b.ch.texts["fb:comment:5"] = archive.NewStoredTexts(1, "نص آخر")
	b.exec(`UPDATE analysis.comment_holds SET left_out = true WHERE content_id = 'fb:comment:0'`)
	gone := b.item("fb:comment:1", "")
	gone.Status, gone.ObservedAt = core.StatusDeleted, b.at.Add(time.Minute)
	b.ingest(gone)
	b.exec(`INSERT INTO analysis.media_jobs (media_id, owner_content_id, platform, kind, role, bucket, key, ack_format, state)
		VALUES ('m1', 'fb:comment:2', 'facebook', 'image', 'avatar', 'b', 'k', 'x', 'pending')`)

	b.run(b.job.Check)
	b.want("dropped", b.ids(checks), "[6/4/0/1/1/2/4]")
	b.want("still held", b.ids(heldIDs), "[fb:comment:4 fb:comment:5]")
	b.want("the piece", b.ids(`SELECT piece > $1 FROM analysis.comment_holds`, b.at.Add(3*time.Hour)), "[true true]")
	b.want("the deleted one's rank", b.ids(`SELECT content_id FROM analysis.comment_ranks WHERE score < 0`), "[fb:comment:1]")
	b.want("the picture's time", b.ids(`SELECT owner_created_at = $1 FROM analysis.media_jobs`, b.at), "[true]")
	if o, err := b.s.OwnerContext(ctx, "fb:comment:2"); err != nil || !o.HeldAt.Equal(b.at) {
		t.Fatalf("the picture's owner: %+v, %v", o, err)
	}
	if n, err := b.s.CommentsLeftOut(ctx); err != nil || n["facebook"] != 1 {
		t.Fatalf("left out: %v, %v", n, err)
	}
	if c, err := b.s.Commenter(ctx, "fb:account:2", 10); err != nil || c.Comments != 1 || c.Pages != 1 {
		t.Fatalf("the commenter: %+v, %v", c, err)
	}

	// The two that stayed are looked up with their new piece; the counts of
	// three climb, one of them deleted, one never seen.
	var counts []core.CommentCounts
	for i, id := range []string{"fb:comment:1", "fb:comment:2", "fb:comment:99"} {
		counts = append(counts, core.CommentCounts{ContentID: id, PostID: fmt.Sprintf("fb:post:%d", 10+i), Platform: "facebook", Score: 50, ObservedAt: b.at.Add(time.Hour)})
	}
	if _, err := b.s.UpsertCommentCounts(ctx, counts); err != nil {
		t.Fatal(err)
	}
	if run, err := b.s.RankComments(ctx, 1, 1, 100, b.plan); err != nil || run.Fetch != 2 {
		t.Fatalf("ranked: %+v, %v", run, err)
	}
	b.run(b.job.Fetch)
	b.want("read", b.ids(`SELECT concat_ws(' ', c.content_id, c.read_reason, c.thread_id, c.parent_id, i.state) FROM analysis.content_items c
		JOIN analysis.content_index i USING (content_id)`), "[fb:comment:2 top fb:post:11 fb:post:11 queued]")
	b.want("to be tried again", b.ids(`SELECT content_id || ' ' || tries || ' ' || (next_at BETWEEN now() + interval '9 minutes' AND now() + interval '11 minutes')::text
		FROM analysis.comment_fetches`), "[fb:comment:99 1 true]")
	for range 6 {
		b.exec(`UPDATE analysis.comment_fetches SET next_at = now()`)
		b.run(b.job.Fetch)
	}
	b.want("given up", b.ids(`SELECT tries || ' ' || (next_at = 'infinity')::text FROM analysis.comment_fetches`), "[7 true]")
	if run, err := b.s.RankComments(ctx, 1, 1, 100, b.plan); err != nil || run.Fetch != 0 {
		t.Fatalf("ranked again: %+v, %v", run, err)
	}

	// ClickHouse has them by the next time: the second piece goes too.
	b.ch.texts["fb:comment:4"] = archive.NewStoredTexts(b.at.UnixMicro(), "تعليق 4")
	b.ch.texts["fb:comment:5"] = archive.NewStoredTexts(b.at.UnixMicro(), "تعليق 5")
	b.now = b.now.Add(12 * time.Hour)
	b.run(b.job.Check)
	b.want("dropped later", b.ids(checks), "[6/4/0/1/1/2/4 2/2/0/0/0/0/2]")
	b.want("held at the end", b.ids(heldIDs), "[]")
}

// TestWaitingStay: what waits for its turn to be read stays when its piece, or
// the old list, goes: a comment over the day's limit of the followed names, and
// one that waits for the money of the set read in full. Once it was read or has
// left its list it goes with the piece it is in by then.
func TestWaitingStay(t *testing.T) {
	b := newBench(t, oldHeld(3))
	b.job.Drop, b.job.DropOld, b.s.HoldsGo = true, true, true
	for i := 3; i < 7; i++ {
		it := b.item(fmt.Sprintf("fb:comment:%d", i), "نص")
		b.ingest(it)
		b.ch.texts[it.ContentID] = archive.NewStoredTexts(it.Version, it.Text)
	}
	b.exec(`INSERT INTO analysis.tracked_names (id, text, place) OVERRIDING SYSTEM VALUE VALUES (1, 'x', 0), (2, 'y', 1)`)
	b.exec(`INSERT INTO analysis.tracked_name_waiting (content_id, name_id, created_at)
		SELECT 'fb:comment:' || c, n, now() FROM unnest('{0,3,6}'::int[]) c, generate_series(1, 2) n`)
	b.exec(`INSERT INTO analysis.full_read_waiting (content_id, source_id, post_id, created_at)
		SELECT 'fb:comment:' || c, 'fb:page:1', 'fb:post:1', now() FROM unnest('{1,3,4,99}'::int[]) c`)
	b.exec(`UPDATE analysis.comment_holds SET read_at = now(), left_out = true WHERE content_id = 'fb:comment:6'`)
	b.exec(`UPDATE analysis.comment_holds SET left_out = true WHERE content_id = 'fb:comment:4'`)

	b.run(b.job.Check)
	b.want("the piece", b.ids(checks), "[4/4/0/0/0/2/2]")
	b.want("held", b.ids(heldIDs), "[fb:comment:0 fb:comment:1 fb:comment:2 fb:comment:3 fb:comment:4]")
	b.run(b.job.Old)
	b.want("the old list", b.ids(checks), "[3/3/0/0/0/2/1 4/4/0/0/0/2/2]")
	b.want("its table", b.ids(oldList), "[0]")
	b.want("held then", b.ids(heldIDs), "[fb:comment:0 fb:comment:1 fb:comment:3 fb:comment:4]")
	if n, err := b.s.CommentsLeftOut(context.Background()); err != nil || n["facebook"] != 1 {
		t.Fatalf("left out: %v, %v", n, err) // the one still held, once
	}

	b.exec(`DELETE FROM analysis.tracked_name_waiting`)
	b.exec(`DELETE FROM analysis.full_read_waiting WHERE content_id <> 'fb:comment:4'`)
	b.now = b.now.Add(12 * time.Hour)
	b.run(b.job.Check)
	b.want("later", b.ids(heldIDs), "[fb:comment:4]")
	b.exec(`DELETE FROM analysis.full_read_waiting`)
	b.now = b.now.Add(12 * time.Hour)
	b.run(b.job.Check)
	b.want("at the end", b.ids(heldIDs), "[]")
}

// TestStays: with too many of a piece's comments missing in ClickHouse nothing
// moves and nothing goes; it is looked up again hours later.
func TestStays(t *testing.T) {
	defer func(n float64) { moveLeast = n }(moveLeast)
	moveLeast = 1
	b := newBench(t)
	b.job.Drop, b.s.HoldsGo = true, true
	for i := range 3 {
		b.ingest(b.item(fmt.Sprintf("fb:comment:%d", i), "نص"))
	}
	b.ch.texts["fb:comment:0"] = archive.NewStoredTexts(b.at.UnixMicro(), "نص")
	b.run(b.job.Check)
	b.want("looked up", b.ids(checks), "[3/1/0/0/2/0/-1]")
	b.want("held", b.ids(heldIDs), "[fb:comment:0 fb:comment:1 fb:comment:2]")
	b.now = b.now.Add(time.Hour)
	b.ch.texts["fb:comment:1"], b.ch.texts["fb:comment:2"] = b.ch.texts["fb:comment:0"], b.ch.texts["fb:comment:0"]
	b.exec(`UPDATE analysis.comment_hold_pieces SET checked_at = $1`, b.now.Add(-time.Hour))
	b.run(b.job.Check)
	b.want("too early", b.ids(heldIDs), "[fb:comment:0 fb:comment:1 fb:comment:2]")
	b.now = b.now.Add(3 * time.Hour)
	b.run(b.job.Check)
	b.want("later", b.ids(checks), "[3/3/0/0/0/0/3]")
}

// TestRowsPerHour: no more is read in an hour than allowed; the next hour goes
// on.
func TestRowsPerHour(t *testing.T) {
	b := newBench(t)
	b.job.Drop, b.s.HoldsGo = true, true
	b.ingest(b.item("fb:comment:0", "نص"), b.item("fb:comment:1", "نص"))
	b.ch.texts["fb:comment:0"] = archive.NewStoredTexts(b.at.UnixMicro(), "نص")
	b.ch.texts["fb:comment:1"] = b.ch.texts["fb:comment:0"]
	b.now = b.now.Truncate(time.Hour)
	b.ch.rows, b.job.Rows = 40, 100
	b.job.hour, b.job.used = b.now, 50
	b.run(b.job.Check)
	b.want("no rows left", b.ids(checks), "[]")
	asked := b.ch.asked
	b.now = b.now.Add(10 * time.Minute)
	b.run(b.job.Check)
	if b.ch.asked != asked {
		t.Fatal("asked again within the hour")
	}
	b.now = b.now.Add(time.Hour)
	b.run(b.job.Check)
	b.want("the next hour", b.ids(checks), "[2/2/0/0/0/0/2]")

	// One batch that needs more than an hour's rows is an error, not a wait
	// for ever.
	b.ingest(b.item("fb:comment:3", "نص"))
	b.exec(`UPDATE analysis.comment_holds SET piece = piece`)
	b.now, b.ch.rows = b.now.Add(24*time.Hour), 1000
	if err := b.job.Check(context.Background()); err == nil {
		t.Fatal("a batch above the hour's rows passes")
	}
}

// TestWaitsForTheCount: with the keyword discovery on, a piece stays until its
// day has been counted.
func TestWaitsForTheCount(t *testing.T) {
	b := newBench(t)
	b.job.Drop, b.job.Counted, b.s.HoldsGo = true, true, true
	b.ingest(b.item("fb:comment:0", "نص"))
	b.ch.texts["fb:comment:0"] = archive.NewStoredTexts(b.at.UnixMicro(), "نص")
	b.run(b.job.Check)
	b.want("before the count", b.ids(heldIDs), "[fb:comment:0]")
	if late := testutil.ToFloat64(ametrics.HeldPieceLate); late < 3*3600 || late > 6*3600 {
		t.Fatalf("late by %v seconds, want 3 to 6 hours", late)
	}
	b.exec(`INSERT INTO analysis.keyword_discovery_days (day, items, matched, groups, terms) VALUES (($1::timestamptz AT TIME ZONE 'Asia/Baghdad')::date, 1, 0, 0, 0)`, b.at)
	b.run(b.job.Check)
	b.want("after it", b.ids(heldIDs), "[]")
	if late := testutil.ToFloat64(ametrics.HeldPieceLate); late != 0 {
		t.Fatalf("late by %v seconds with none waiting", late)
	}
	if b.ch.asked != 1 {
		t.Fatalf("asked for %d", b.ch.asked)
	}
}

// TestMissingTogether: comments missing in ClickHouse that stand together at
// the start of a piece all stay, like any others.
func TestMissingTogether(t *testing.T) {
	defer func(n float64) { moveLeast = n }(moveLeast)
	moveLeast = 1
	b := newBench(t)
	b.job.Drop, b.s.HoldsGo = true, true
	for i := range 100 {
		it := b.item(fmt.Sprintf("fb:comment:%03d", i), "نص")
		b.ingest(it)
		if i >= 4 {
			b.ch.texts[it.ContentID] = archive.NewStoredTexts(it.Version, it.Text)
		}
	}
	b.run(b.job.Check)
	b.want("held", b.ids(heldIDs), "[fb:comment:000 fb:comment:001 fb:comment:002 fb:comment:003]")
	b.want("looked up", b.ids(checks), "[100/96/0/0/4/4/96]")
}

// oldHeld holds n comments as they were held before the pieces, whole, and
// ClickHouse has them.
func oldHeld(n int) func(*bench) {
	return func(b *bench) {
		b.s.ShortHolds = false
		for i := range n {
			it := b.item(fmt.Sprintf("fb:comment:%d", i), fmt.Sprintf("تعليق %d", i))
			b.ingest(it)
			b.ch.texts[it.ContentID] = archive.NewStoredTexts(it.Version, it.Text)
		}
		b.s.ShortHolds = true
	}
}

const oldList = `SELECT count(*) FROM pg_class WHERE oid = to_regclass('analysis.comment_holds_first')`

// TestOldList: the list from before the pieces is looked up and only counted
// at first; it goes last, after a piece, and what ClickHouse lacks stays.
func TestOldList(t *testing.T) {
	b := newBench(t, oldHeld(4))
	b.job.Drop, b.s.HoldsGo = true, true
	gone := b.item("fb:comment:1", "")
	gone.Status, gone.ObservedAt = core.StatusDeleted, b.at.Add(time.Minute)
	b.ingest(gone)
	delete(b.ch.texts, "fb:comment:3")
	it := b.item("fb:comment:9", "نص")
	b.ingest(it)
	b.ch.texts[it.ContentID] = archive.NewStoredTexts(it.Version, it.Text)

	b.run(b.job.Old)
	b.want("only counted", b.ids(checks), "[4/3/0/0/1/0/-1]")
	b.run(b.job.Old)
	b.job.DropOld = true
	b.run(b.job.Old)
	b.want("no piece has gone yet", b.ids(checks), "[4/3/0/0/1/0/-1]")
	if b.ch.asked != 4 {
		t.Fatalf("asked for %d", b.ch.asked)
	}

	b.run(b.job.Check)
	b.want("the piece", b.ids(checks), "[4/3/0/0/1/0/-1 1/1/0/0/0/0/1]")
	b.want("the old list is there", b.ids(heldIDs), "[fb:comment:0 fb:comment:1 fb:comment:2 fb:comment:3]")
	b.run(b.job.Old)
	b.want("gone", b.ids(checks), "[4/3/0/0/1/1/3 1/1/0/0/0/0/1]")
	b.want("held", b.ids(heldIDs), "[fb:comment:3]")
	b.want("the deleted one's rank", b.ids(`SELECT content_id FROM analysis.comment_ranks WHERE score < 0`), "[fb:comment:1]")
	b.want("its table", b.ids(oldList), "[0]")
	if _, err := b.s.HoldPieces(context.Background(), b.now); err != nil {
		t.Fatal(err)
	}
	asked := b.ch.asked
	b.run(b.job.Old)
	if b.want("its table later", b.ids(oldList), "[0]"); b.ch.asked != asked {
		t.Fatal("asked again")
	}
}

// TestOldListWaitsADay: a list ClickHouse had too little of is looked up again
// a day later, not at once.
func TestOldListWaitsADay(t *testing.T) {
	defer func(n float64) { moveLeast = n }(moveLeast)
	moveLeast = 1
	b := newBench(t, oldHeld(4))
	b.job.Drop, b.job.DropOld, b.s.HoldsGo = true, true, true
	b.exec(`INSERT INTO analysis.comment_hold_pieces (piece, checked_at, comments, same, newer, other, missing, dropped_at, dropped)
		VALUES ($1, now(), 0, 0, 0, 0, 0, now(), 0)`, b.at)
	two := map[string]archive.StoredTexts{"fb:comment:1": b.ch.texts["fb:comment:1"], "fb:comment:3": b.ch.texts["fb:comment:3"]}
	for id := range two {
		delete(b.ch.texts, id)
	}
	b.now = time.Now() // as the database's, by which a lookup is stored
	b.run(b.job.Old)
	maps.Copy(b.ch.texts, two)
	b.now = b.now.Add(23 * time.Hour)
	b.run(b.job.Old)
	if b.want("there", b.ids(oldList), "[1]"); b.ch.asked != 4 {
		t.Fatalf("asked for %d within the day", b.ch.asked)
	}
	b.now = b.now.Add(2 * time.Hour)
	b.run(b.job.Old)
	if b.want("gone", b.ids(oldList), "[0]"); b.ch.asked != 8 {
		t.Fatalf("asked for %d", b.ch.asked)
	}
}

// TestOldListInTurns: a run stops when the hour's rows are used up and the next
// goes on there; while the table is in use the list waits without being looked
// up again.
func TestOldListInTurns(t *testing.T) {
	defer func(n int, p []time.Duration) { batch, dropPauses = n, p }(batch, dropPauses)
	batch, dropPauses = 2, []time.Duration{0}
	b := newBench(t, oldHeld(5))
	b.job.Drop, b.job.DropOld, b.job.Rows, b.s.HoldsGo = true, true, 4, true
	b.exec(`INSERT INTO analysis.comment_hold_pieces (piece, checked_at, comments, same, newer, other, missing, dropped_at, dropped)
		VALUES ($1, now(), 0, 0, 0, 0, 0, now(), 0)`, b.at)
	b.now = b.now.Truncate(time.Hour)
	b.run(b.job.Old)
	b.run(b.job.Old)
	if b.ch.asked != 4 {
		t.Fatalf("asked for %d in the first hour", b.ch.asked)
	}
	ctx := context.Background()
	tx, err := b.s.DB.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT count(*) FROM analysis.comment_holds`); err != nil {
		t.Fatal(err)
	}
	b.now = b.now.Add(time.Hour)
	b.run(b.job.Old)
	b.want("in use", b.ids(oldList), "[1]")
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	b.run(b.job.Old)
	b.want("gone", b.ids(checks), "[5/5/0/0/0/0/5 0/0/0/0/0/0/0]")
	b.want("held", b.ids(heldIDs), "[]")
	if b.ch.asked != 5 {
		t.Fatalf("asked for %d in all", b.ch.asked)
	}
}
