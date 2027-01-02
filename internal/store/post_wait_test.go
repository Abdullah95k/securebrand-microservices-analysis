package store

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

func postPlan(it *core.Item) Plan {
	p := Plan{Route: core.RouteFor(it, 0), Lane: core.LaneBatch, Priority: core.PriorityNormal, Read: core.ReadPost}
	switch it.SourceID {
	case "fb:page:hot":
		p.Lane, p.Priority = core.LaneRealtime, core.PriorityUrgent
	case "fb:page:old":
		p.Priority = core.PriorityHistory
	}
	p.NoWait = strings.Contains(it.Text, "زين العراق")
	return p
}

func postWaitStore(t *testing.T) (*Store, time.Time) {
	t.Helper()
	s := testStore(t)
	s.PostWait = PostWait{For: 4 * time.Hour, First: 30 * time.Minute, Late: 72 * time.Hour, Again: true, NoText: true}
	return s, time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
}

func waitPost(at time.Time, name, text string, media ...string) *core.Item {
	id := "fb:post:" + name
	return &core.Item{ContentID: id, Platform: "facebook", Kind: core.KindPost, SourceID: "fb:page:1", ThreadID: id, AuthorKey: []byte{1},
		CreatedAt: at, ObservedAt: at, Text: text, Status: core.StatusVisible, Version: 1, MediaIDs: media}
}

// file announces a file of a post, in the state given.
func file(t *testing.T, s *Store, at time.Time, post, id, state string) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.InsertMediaJobs(ctx, []*core.MediaJob{{MediaID: id, OwnerContentID: "fb:post:" + post, Platform: "facebook", SourceID: "fb:page:1",
		Kind: "image", Role: "content", Bucket: "b", Key: "k", DeleteAfter: time.Now().Add(72 * time.Hour), AckFormat: core.AckFB}}, "analysis"); err != nil {
		t.Fatal(err)
	}
	exec(t, s, `UPDATE analysis.media_jobs SET state = $2 WHERE media_id = $1`, id, state)
	if state == "done" {
		exec(t, s, `INSERT INTO analysis.media_analyses (media_id, owner_content_id, platform, kind, analyzed_at, provider, model, prompt_version, taxonomy_version, description, result)
			VALUES ($1, $2, 'facebook', 'image', $3, 'p', 'm', 'p5', 't1', 'A bridge.', '{"description":"A bridge.","sentiment":"negative","topics":["roads"]}')`, id, "fb:post:"+post, at)
	}
}

func exec(t *testing.T, s *Store, q string, args ...any) {
	t.Helper()
	if _, err := s.DB.Exec(context.Background(), q, args...); err != nil {
		t.Fatal(err)
	}
}

func counts(cs []PlatformCount) map[string]int64 {
	out := map[string]int64{}
	for _, c := range cs {
		out[c.What] += c.N
	}
	return out
}

// due is how long the post's queue entry still waits, in minutes, rounded
// (-1: it isn't queued).
func due(t *testing.T, s *Store, post string) int {
	t.Helper()
	var n int
	if err := s.DB.QueryRow(context.Background(), `SELECT coalesce((SELECT round(greatest(extract(epoch FROM not_before - now()), 0) / 60)::int
		FROM analysis.analysis_queue WHERE content_id = $1), -1)`, "fb:post:"+post).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A new post waits for its pictures and videos, each kind of wait as long as
// it says, and no other post does.
func TestPostsWaitForTheirFiles(t *testing.T) {
	s, at := postWaitStore(t)
	ctx := context.Background()
	hot, old := waitPost(at, "hot", "عاجل", "h1"), waitPost(at, "old", "قديم", "o1")
	hot.SourceID, old.SourceID = "fb:page:hot", "fb:page:old"
	posts := []*core.Item{waitPost(at, "read", "خبر", "a1"), waitPost(at, "half", "خبر", "b1", "b2"), waitPost(at, "none", "خبر"), waitPost(at, "later", "خبر"),
		waitPost(at, "missing", "خبر", "e1"), waitPost(at, "unread", "خبر", "f1"), hot, old, waitPost(at, "brand", "خبر عن زين العراق", "g1")}
	if _, err := s.Ingest(ctx, posts, postPlan); err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"read": 240, "half": 240, "none": 30, "later": 30, "missing": 240, "unread": 240, "hot": 0, "old": 0, "brand": 0}
	got := map[string]int{}
	for name := range want {
		got[name] = due(t, s, name)
	}
	if !maps.Equal(got, want) {
		t.Errorf("waiting for %v minutes, want %v", got, want)
	}
	file(t, s, at, "read", "a1", "done")
	file(t, s, at, "half", "b1", "done")
	file(t, s, at, "later", "d1", "pending")
	file(t, s, at, "unread", "f1", "skipped")
	end := func(want map[string]int64) {
		t.Helper()
		cs, err := s.EndMediaWaits(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got := counts(cs); !maps.Equal(got, want) {
			t.Errorf("ended %v, want %v", got, want)
		}
	}
	end(map[string]int64{"ready": 1, "unread": 1})
	if due(t, s, "read") != 0 || due(t, s, "unread") != 0 || due(t, s, "half") != 240 || due(t, s, "later") != 240 {
		t.Errorf("after the first round: read %d, unread %d, half %d, later %d", due(t, s, "read"), due(t, s, "unread"), due(t, s, "half"), due(t, s, "later"))
	}
	if cs, err := s.Claim(ctx, core.LaneBatch, core.RoutePost, 10, time.Minute, 0); err != nil || len(cs) != 4 {
		t.Errorf("claimed %d (%v), want the two, the old one and the brand's", len(cs), err)
	}
	end(map[string]int64{})
	// Half an hour later: the one without a file goes, and the one whose
	// second file was never announced.
	later := func(minutes int) {
		exec(t, s, `UPDATE analysis.media_waits SET since = since - make_interval(mins => $1), until = until - make_interval(mins => $1)`, minutes)
		exec(t, s, `UPDATE analysis.media_jobs SET received_at = received_at - make_interval(mins => $1)`, minutes)
		exec(t, s, `UPDATE analysis.analysis_queue SET not_before = not_before - make_interval(mins => $1)`, minutes)
	}
	later(31)
	end(map[string]int64{"none": 1, "ready": 1})
	later(200)
	end(map[string]int64{})
	later(10)
	end(map[string]int64{"missing": 2})
	if n := count(t, s, `SELECT count(*) FROM analysis.media_waits`); n != 0 {
		t.Errorf("%d waits left", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.analysis_queue WHERE not_before > now()`); n != 0 {
		t.Errorf("%d posts still wait", n)
	}
}

// An edit neither ends the wait nor begins it again, and a post that gets its
// text only then waits as long as one that had it from the start. One that
// names a client's brand now is read at once.
func TestPostWaitAndEdits(t *testing.T) {
	s, at := postWaitStore(t)
	ctx := context.Background()
	ingest := func(version int64, its ...*core.Item) {
		t.Helper()
		for _, it := range its {
			it.Version, it.ObservedAt = version, at.Add(time.Duration(version)*time.Minute)
		}
		if _, err := s.Ingest(ctx, its, postPlan); err != nil {
			t.Fatal(err)
		}
	}
	ingest(1, waitPost(at, "a", "عنوان", "a1"), waitPost(at, "b", "", "b1"), waitPost(at, "c", "", "c1"))
	kinds := func(want string) {
		t.Helper()
		var got string
		if err := s.DB.QueryRow(ctx, `SELECT string_agg(right(content_id, 1) || ':' || kind, ' ' ORDER BY content_id) FROM analysis.media_waits`).Scan(&got); err != nil || got != want {
			t.Errorf("waits %q (%v), want %q", got, err, want)
		}
	}
	kinds("a:first b:no_text c:no_text")
	if due(t, s, "b") != -1 {
		t.Error("a post without text is queued")
	}
	exec(t, s, `UPDATE analysis.media_waits SET since = since - interval '1 hour', until = until - interval '1 hour'`)
	exec(t, s, `UPDATE analysis.analysis_queue SET not_before = not_before - interval '1 hour'`)
	ingest(2, waitPost(at, "a", "عنوان ووصف", "a1"), waitPost(at, "b", "وصف", "b1"))
	kinds("a:first b:first c:no_text")
	if a, b := due(t, s, "a"), due(t, s, "b"); a != 180 || b != 180 {
		t.Errorf("after the edit they wait %d and %d minutes, want 180", a, b)
	}
	ingest(3, waitPost(at, "a", "عنوان ووصف عن زين العراق", "a1"), waitPost(at, "c", "زين العراق", "c1"))
	kinds("b:first")
	if _, err := s.EndMediaWaits(ctx); err != nil {
		t.Fatal(err)
	}
	if a, b, c := due(t, s, "a"), due(t, s, "b"), due(t, s, "c"); a != 0 || b != 180 || c != 0 {
		t.Errorf("after an edit that names a brand they wait %d, %d and %d minutes, want 0, 180 and 0", a, b, c)
	}
}

// Of the posts read without their files those with little text come first, then
// the last read: a day allows only so many.
func TestLittleTextReadAgainFirst(t *testing.T) {
	s, at := postWaitStore(t)
	s.PostWait.Little = 60
	ctx := context.Background()
	long := strings.Repeat("كلام طويل عن الخبر ", 5)
	var want []string
	for i, text := range []string{long, "شوفوا https://example.com/" + strings.Repeat("a", 80), long, "خبر"} {
		name := fmt.Sprintf("p%d", i)
		p := waitPost(at, name, text, "m"+name)
		if _, err := s.Ingest(ctx, []*core.Item{p}, postPlan); err != nil {
			t.Fatal(err)
		}
		readPost(t, s, p, 0, core.Result{Sentiment: core.SentimentNeutral, Topics: []string{"other"}})
		exec(t, s, `UPDATE analysis.media_waits SET since = now() - make_interval(mins => $2) WHERE content_id = $1`, p.ContentID, 100-i)
		file(t, s, at, name, "m"+name, "done")
		want = append(want, p.ContentID)
	}
	want = []string{want[3], want[1], want[2], want[0]}
	came := func() []string {
		t.Helper()
		ls, err := s.MediaCame(ctx, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, l := range ls {
			got = append(got, l.Item.ContentID)
		}
		return got
	}
	if got := came(); !slices.Equal(got, want) {
		t.Errorf("in the order %v, want %v", got, want)
	}
	// A longer text from an edit: it waits with the others.
	p := waitPost(at, "p3", long, "mp3")
	p.Version, p.ObservedAt = 2, at.Add(time.Minute)
	if _, err := s.Ingest(ctx, []*core.Item{p}, postPlan); err != nil {
		t.Fatal(err)
	}
	readPost(t, s, p, 0, core.Result{Sentiment: core.SentimentNeutral, Topics: []string{"other"}})
	if got, want := came(), []string{want[1], want[0], want[2], want[3]}; !slices.Equal(got, want) {
		t.Errorf("after the edit in the order %v, want %v", got, want)
	}
}

func readPost(t *testing.T, s *Store, it *core.Item, seen int16, r core.Result) WriteStats {
	t.Helper()
	r.Lang, r.Dialect, r.Script, r.Intent, r.Emotion, r.Toxicity = "ar", "none", "arabic", "other", "none", "none"
	ws, err := s.WriteResults(context.Background(), []ItemResult{{Item: *it, Route: core.RoutePost, InputHash: it.InputHash(), Result: r, MediaSeen: &seen,
		Prov: core.Provenance{Provider: "fake", Model: "m", PromptVersion: "p5+pmedia", TaxonomyVersion: "t1", SchemaVersion: "s5", Route: core.RoutePost,
			Lane: core.LaneBatch, AnalyzedAt: time.Now()}}}, RequestOutcome{ID: uuid.Nil})
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

// A post read without its files is read once more when they come, and only
// once; an old one isn't.
func TestPostReadAgainForItsFiles(t *testing.T) {
	s, at := postWaitStore(t)
	ctx := context.Background()
	p, seen, old := waitPost(at, "1", "افتتاح الجسر", "m1"), waitPost(at, "2", "افتتاح الجسر", "m2"), waitPost(at, "3", "افتتاح", "m3")
	old.SourceID = "fb:page:old"
	if _, err := s.Ingest(ctx, []*core.Item{p, seen, old}, postPlan); err != nil {
		t.Fatal(err)
	}
	neutral := core.Result{Sentiment: core.SentimentNeutral, Topics: []string{"other"}}
	readPost(t, s, p, 0, neutral)
	readPost(t, s, seen, 1, neutral)
	readPost(t, s, old, 0, neutral)
	if n := count(t, s, `SELECT count(*) FROM analysis.media_waits WHERE kind = 'late' AND content_id = 'fb:post:1'`); n != 1 || count(t, s, `SELECT count(*) FROM analysis.media_waits`) != 1 {
		t.Fatalf("waiting late: %d", n)
	}
	came := func() []LateMedia {
		t.Helper()
		ls, err := s.MediaCame(ctx, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		return ls
	}
	if ls := came(); len(ls) != 0 {
		t.Fatalf("%d came before the file was read", len(ls))
	}
	for i, id := range []string{"1", "2", "3"} {
		file(t, s, at, id, fmt.Sprintf("m%d", i+1), "done")
	}
	ls := came()
	if len(ls) != 1 || ls[0].Item.ContentID != p.ContentID || ls[0].Read == nil || ls[0].Read.Sentiment != core.SentimentNeutral || len(ls[0].Files) != 1 || ls[0].Files[0].Sentiment != "negative" {
		t.Fatalf("came: %+v", ls)
	}
	again := Plan{Route: core.RoutePost, Lane: core.LaneBatch, Priority: core.PriorityBackground}
	for i, want := range []bool{true, false} {
		if ok, err := s.ReadForMedia(ctx, &ls[0], again); err != nil || ok != want {
			t.Errorf("time %d: %v, %v", i+1, ok, err)
		}
	}
	if n, err := s.ReadAgainSince(ctx, time.Now().Add(-time.Minute)); err != nil || n != 1 {
		t.Errorf("read again today: %d, %v", n, err)
	}
	cs, err := s.Claim(ctx, core.LaneBatch, core.RoutePost, 10, time.Minute, 0)
	if err != nil || len(cs) != 1 || cs[0].Reason != ReasonMedia {
		t.Fatalf("claimed %+v, %v", cs, err)
	}
	// With as much as before it would be a duplicate; it saw one file more.
	if ws := readPost(t, s, p, 0, neutral); ws.Duplicate != 1 {
		t.Errorf("the same reading again: %+v", ws)
	}
	if ws := readPost(t, s, p, 1, core.Result{Sentiment: "negative", Topics: []string{"roads"}}); ws.Written != 1 {
		t.Errorf("the reading with the file: %+v", ws)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.analyses WHERE content_id = 'fb:post:1' AND is_current AND media_seen = 1 AND sentiment = 'negative'`); n != 1 {
		t.Error("it isn't the current one")
	}
	// Never a third time, whatever comes.
	readPost(t, s, p, 0, core.Result{Sentiment: "positive"})
	if ls := came(); len(ls) != 0 {
		t.Errorf("%d would be read a third time", len(ls))
	}
}

// A post without a word of its own is read once one of its files was.
func TestPostWithoutTextIsReadForItsFiles(t *testing.T) {
	s, at := postWaitStore(t)
	ctx := context.Background()
	p, q := waitPost(at, "1", "", "m1"), waitPost(at, "2", "", "m2")
	if _, err := s.Ingest(ctx, []*core.Item{p, q}, postPlan); err != nil {
		t.Fatal(err)
	}
	file(t, s, at, "1", "m1", "done")
	file(t, s, at, "2", "m2", "failed")
	ls, err := s.MediaCame(ctx, true, 10)
	if err != nil || len(ls) != 1 || ls[0].Item.ContentID != p.ContentID || ls[0].Read != nil {
		t.Fatalf("came: %+v, %v", ls, err)
	}
	if ok, err := s.ReadForMedia(ctx, &ls[0], postPlan(p)); err != nil || !ok {
		t.Fatalf("queued: %v, %v", ok, err)
	}
	cs, err := s.Claim(ctx, core.LaneBatch, core.RoutePost, 10, time.Minute, 0)
	if err != nil || len(cs) != 1 || cs[0].Item.ContentID != p.ContentID {
		t.Fatalf("claimed %+v, %v", cs, err)
	}
	readPost(t, s, p, 1, core.Result{Sentiment: "negative"})
	if n := count(t, s, `SELECT count(*) FROM analysis.content_items i JOIN analysis.content_index x USING (content_id)
		WHERE i.skip_reason IS NULL AND x.state = 'analyzed'`); n != 1 {
		t.Errorf("%d posts read", n)
	}
	if got, err := s.MediaWaiting(ctx); err != nil || got["no_text"] != 1 || got["late"] != 0 {
		t.Errorf("waiting %v, %v", got, err)
	}
	// The other's time runs out.
	exec(t, s, `UPDATE analysis.media_waits SET until = now()`)
	if cs, err := s.ExpireMediaWaits(ctx); err != nil || !maps.Equal(counts(cs), map[string]int64{"no_text": 1}) {
		t.Errorf("expired %v, %v", cs, err)
	}
}

// With the settings off nothing is noted and nothing waits.
func TestPostWaitOff(t *testing.T) {
	s, at := postWaitStore(t)
	s.PostWait = PostWait{}
	p := waitPost(at, "1", "خبر", "m1")
	if _, err := s.Ingest(context.Background(), []*core.Item{p, waitPost(at, "2", "", "m2")}, postPlan); err != nil {
		t.Fatal(err)
	}
	if due(t, s, "1") != 0 || due(t, s, "2") != -1 {
		t.Errorf("due in %d and %d", due(t, s, "1"), due(t, s, "2"))
	}
	readPost(t, s, p, 0, core.Result{Sentiment: core.SentimentNeutral})
	if n := count(t, s, `SELECT count(*) FROM analysis.media_waits`); n != 0 {
		t.Errorf("%d waits", n)
	}
}

// TestPostWaitsForFilesNamedLater: a post that waits for its files, sent again
// with them named, waits for that many: it isn't an edit.
func TestPostWaitsForFilesNamedLater(t *testing.T) {
	s, at := postWaitStore(t)
	ctx := context.Background()
	ingest := func(version int64, media ...string) IngestStats {
		t.Helper()
		it := waitPost(at, "named", "افتتاح الجسر الجديد", media...)
		it.Version = version
		st, err := s.Ingest(ctx, []*core.Item{it}, postPlan)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	ingest(1)
	if st := ingest(2, "fb:media:1", "fb:media:2"); st.NewFiles != 1 || st.Edited != 0 {
		t.Fatalf("stats %+v, want new files", st)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.media_waits WHERE kind = 'first' AND files = 2`); n != 1 {
		t.Fatal("the post doesn't wait for the files it names now")
	}
	file(t, s, at, "named", "fb:media:1", "done")
	if _, err := s.EndMediaWaits(ctx); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.media_waits`); n != 1 {
		t.Fatal("the post was let go with one of its two files")
	}
	file(t, s, at, "named", "fb:media:2", "done")
	if _, err := s.EndMediaWaits(ctx); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.media_waits`); n != 0 {
		t.Fatal("the post still waits with both files read")
	}
}
