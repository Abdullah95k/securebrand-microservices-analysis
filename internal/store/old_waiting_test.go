package store

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// waitOld puts an old comment of the sample on the list.
func waitOld(t *testing.T, s *Store, it *core.Item) {
	t.Helper()
	p := plan(it)
	p.Priority = core.PriorityHistory
	if st, err := s.Ingest(context.Background(), []*core.Item{it}, func(*core.Item) Plan { return p }); err != nil || st.New != 1 {
		t.Fatalf("%s: %+v %v", it.ContentID, st, err)
	}
}

func oldComment(id, text string) *core.Item {
	now := time.Now().UTC().Truncate(time.Second)
	it := counted(comment(id, text, now.AddDate(0, -2, 0), "u"+id), 0)
	it.ObservedAt = now.Add(-time.Minute)
	it.Version = it.ObservedAt.UnixMicro()
	return it
}

func lookOld(t *testing.T, s *Store) (out []OldUnread) {
	t.Helper()
	out, last, err := s.OldUnread(context.Background(), "", 100)
	if err != nil || last == "" {
		t.Fatalf("looked up to %q: %v", last, err)
	}
	return out
}

func holdOld(t *testing.T, s *Store, cs []OldUnread) int64 {
	t.Helper()
	n, err := s.HoldOld(context.Background(), cs, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestHoldOld: a comment put back among those held is there as it would be had
// it been held when it came, once, and nothing of it is left on the list.
func TestHoldOld(t *testing.T) { bothHolds(t, testHoldOld) }

func testHoldOld(t *testing.T, s *Store) {
	ctx := context.Background()
	s.CommentShare, s.CommentTop, s.ShortHolds, s.EmbedEnabled = 1, 3, true, true
	it := oldComment("fb:comment:1", "#بغداد السلام عليكم @someone")
	it.LangHint, it.Hashtags, it.AuthorID = "ar", []string{"بغداد"}, "fb:account:7"
	reply := oldComment("fb:comment:2", "رد")
	reply.Kind, reply.ParentID, reply.Depth = core.KindReply, "fb:comment:1", 1
	record := func(id string) (it core.Item) {
		t.Helper()
		var rec []byte
		if err := s.DB.QueryRow(ctx, `SELECT `+heldItem+` FROM analysis.comment_holds h WHERE h.content_id = $1 AND h.status = 'visible' AND h.read_at IS NULL`, id).
			Scan(&rec); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if err := json.Unmarshal(rec, &it); err != nil {
			t.Fatal(err)
		}
		return it
	}
	want := map[string]core.Item{}
	for _, c := range []*core.Item{it, reply} {
		hold(t, s, c, true, true)
		w := record(c.ContentID)
		w.Counted = false // its counts stay with the ranking
		want[c.ContentID] = w
		exec(t, s, `DELETE FROM analysis.comment_holds`)
		waitOld(t, s, c)
	}
	exec(t, s, `DELETE FROM analysis.comment_rank_todo`)
	cs := lookOld(t, s)
	if len(cs) != 2 || cs[0].Busy || cs[1].Busy || cs[0].Full {
		t.Fatalf("looked at %+v, want both, free", cs)
	}
	if at := cs[0].Observed(); !at.Equal(it.ObservedAt) {
		t.Fatalf("seen at %v, want %v", at, it.ObservedAt)
	}
	if n := holdOld(t, s, cs); n != 2 {
		t.Fatalf("%d held, want 2", n)
	}
	for id, w := range want {
		if got := record(id); !reflect.DeepEqual(got, w) {
			t.Errorf("%s is held as\n%+v, want\n%+v", id, got, w)
		}
	}
	for _, table := range []string{"analysis_queue", "content_items", "content_index", "embed_queue", "replaced_writers", "comment_rank_todo", "comment_rank_later"} {
		if n := count(t, s, `SELECT count(*) FROM analysis.`+table); n != 0 {
			t.Errorf("%d rows left in %s", n, table)
		}
	}
	// Again: nothing is there to be moved.
	if n := holdOld(t, s, cs); n != 0 {
		t.Fatalf("%d held twice", n)
	}
	// It comes again, with room: read, and held no longer.
	exec(t, s, `UPDATE analysis.comment_holds SET observed_at = observed_at - interval '1 hour', version = 1, item = item || '{"Text": "نص قديم"}'`)
	waitOld(t, s, it)
	if n := count(t, s, `SELECT count(*) FROM analysis.comment_holds WHERE content_id = $1 AND read_at IS NULL`, it.ContentID); n != 0 {
		t.Fatal("read and held unread")
	}
	// And goes back to its place there, still once.
	if n := holdOld(t, s, lookOld(t, s)); n != 1 {
		t.Fatalf("%d held again, want 1", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.comment_holds`); n != 2 {
		t.Fatalf("%d rows, want each once", n)
	}
	if got := record(it.ContentID); got.Version != it.Version || got.Text != it.Text {
		t.Fatalf("an older record of it is held: %+v", got)
	}
}

// TestHoldOldKeeps: whatever works on a comment, or has to do with it, keeps it
// on the list, also when that began after it was looked up.
func TestHoldOldKeeps(t *testing.T) { bothHolds(t, testHoldOldKeeps) }

func testHoldOldKeeps(t *testing.T, s *Store) {
	s.CommentShare, s.CommentTop, s.ShortHolds = 1, 3, true
	const id = "fb:comment:1"
	// full: it is given with Full, busy: with Busy; neither: it isn't given.
	for what, x := range map[string]struct {
		change     string
		full, busy bool
	}{
		"on its way":               {`UPDATE analysis.analysis_queue SET request_id = gen_random_uuid(), lease_until = now() + interval '1 hour'`, false, true},
		"claimed":                  {`UPDATE analysis.analysis_queue SET lease_until = now() + interval '1 hour'`, false, true},
		"of the set read in full":  {`UPDATE analysis.analysis_queue SET old_order = 9`, true, true},
		"raised":                   {`UPDATE analysis.analysis_queue SET priority = 1`, false, false},
		"on another route":         {`UPDATE analysis.analysis_queue SET route = 'escalation'`, false, false},
		"on another route as well": {`INSERT INTO analysis.analysis_queue (content_id, route, created_at, source_id, lane, priority, reason) SELECT content_id, 'escalation', created_at, source_id, lane, priority, reason FROM analysis.analysis_queue`, false, true},
		"read before":              {`UPDATE analysis.content_index SET analyzed_hash = text_hash`, false, true},
		"read already":             {`UPDATE analysis.content_index SET state = 'analyzed'`, false, true},
		"deleted":                  {`UPDATE analysis.content_items SET status = 'deleted'`, false, true},
		"failed":                   {`INSERT INTO analysis.dead_letters (content_id, route, attempts) VALUES ('fb:comment:1', 'comment', 5)`, false, true},
		"waiting for a picture":    {`INSERT INTO analysis.media_waits (content_id, created_at, platform, kind, since, until) SELECT content_id, created_at, platform, 'first', now(), now() FROM analysis.content_items`, false, true},
	} {
		s := s
		t.Run(what, func(t *testing.T) {
			for _, table := range []string{"analysis_queue", "content_items", "content_index", "comment_holds", "dead_letters", "media_waits"} {
				exec(t, s, `DELETE FROM analysis.`+table)
			}
			waitOld(t, s, oldComment(id, "نص"))
			before := lookOld(t, s)
			if len(before) != 1 || before[0].Busy || before[0].Full {
				t.Fatalf("%+v, want it free", before)
			}
			exec(t, s, x.change)
			if cs := lookOld(t, s); x.full || x.busy {
				if len(cs) != 1 || cs[0].Full != x.full || cs[0].Busy != x.busy {
					t.Fatalf("looked at again: %+v", cs)
				}
			} else if len(cs) != 0 {
				t.Fatalf("looked at again: %+v, want it left out", cs)
			}
			if n := holdOld(t, s, before); n != 0 || count(t, s, `SELECT count(*) FROM analysis.content_items`) != 1 {
				t.Fatalf("%d held", n)
			}
		})
	}
	t.Run("another text", func(t *testing.T) {
		for _, table := range []string{"analysis_queue", "content_items", "content_index", "comment_holds", "dead_letters", "media_waits"} {
			exec(t, s, `DELETE FROM analysis.`+table)
		}
		waitOld(t, s, oldComment(id, "نص"))
		before := lookOld(t, s)
		edited := oldComment(id, "نص آخر")
		edited.ObservedAt = edited.ObservedAt.Add(30 * time.Second)
		edited.Version = edited.ObservedAt.UnixMicro()
		if _, err := s.Ingest(context.Background(), []*core.Item{edited}, func(it *core.Item) Plan {
			p := plan(it)
			p.Priority = core.PriorityHistory
			return p
		}); err != nil {
			t.Fatal(err)
		}
		if n := holdOld(t, s, before); n != 0 {
			t.Fatalf("%d held with the old text", n)
		}
	})
}

// TestHoldOldNotWhileLocked: a comment being worked on at that moment is passed
// over, not waited for.
func TestHoldOldNotWhileLocked(t *testing.T) {
	s := testStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s.CommentShare, s.CommentTop = 1, 3
	for _, id := range []string{"fb:comment:1", "fb:comment:2", "fb:comment:3"} {
		waitOld(t, s, oldComment(id, "نص "+id))
	}
	cs := lookOld(t, s)
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, q := range []string{`SELECT 1 FROM analysis.content_index WHERE content_id = 'fb:comment:1' FOR UPDATE`,
		`SELECT 1 FROM analysis.analysis_queue WHERE content_id = 'fb:comment:2' FOR UPDATE`} {
		if _, err := tx.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := s.HoldOld(ctx, cs, time.Now()); err != nil || n != 1 {
		t.Fatalf("%d held (%v), want the free one", n, err)
	}
}

// TestFollowedPages: pages of clients, of the portal's sets though these don't
// count yet, and the set read in full, in both forms of a Facebook account's ID.
func TestFollowedPages(t *testing.T) {
	s := testStore(t)
	exec(t, s, `INSERT INTO analysis.clients (client_id, name) VALUES ('c', 'c')`)
	exec(t, s, `INSERT INTO analysis.client_sources (client_id, source_id) VALUES ('c', 'ig:account:1')`)
	exec(t, s, `INSERT INTO analysis.portal_clients (client_id, event_id, sent_at) VALUES ('org', 'e', now())`)
	exec(t, s, `INSERT INTO analysis.portal_sources (client_id, account_id, role, removed_at) VALUES
		('org', 'fb:account:2', 'own', NULL), ('org', 'fb:page:3', 'watched', NULL), ('org', 'tt:account:4', 'watched', now())`)
	exec(t, s, `INSERT INTO analysis.full_read_set (key, kind, source_id) VALUES ('fb:post:5', 'post', 'fb:page:6')`)
	got, err := s.FollowedPages(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if want := []string{"fb:account:2", "fb:account:3", "fb:page:2", "fb:page:3", "fb:post:5", "ig:account:1"}; !slices.Equal(got, want) {
		t.Fatalf("%v, want %v", got, want)
	}
}

// TestOldTopStays: while old top comments wait, those on a page that is
// followed are read all the same.
func TestOldTopStays(t *testing.T) { bothHolds(t, testOldTopStays) }

func testOldTopStays(t *testing.T, s *Store) {
	ctx := context.Background()
	s.CommentShare, s.CommentTop = 0.10, 3
	s.OldTopsWait = func(context.Context) bool { return true }
	s.OldTopStays = func(it *core.Item) bool { return it.SourceID == "fb:page:7" }
	old := func(it *core.Item) Plan {
		p := plan(it)
		p.Priority = core.PriorityHistory
		return p
	}
	ids, _ := outOfSample("fb:comment:s", 0.10, 2)
	for i, id := range ids {
		it := counted(oldComment(id, "تعليق"), 5)
		if i == 0 {
			it.SourceID = "fb:page:7"
		}
		if st, err := s.Ingest(ctx, []*core.Item{it}, old); err != nil || st.NotSampled != 1 {
			t.Fatalf("held: %+v %v", st, err)
		}
	}
	run, err := s.RankComments(ctx, 3, 1, 100, old)
	if err != nil || run.Waits["facebook"] != 1 || run.Read["facebook"][core.ReadTop] != 1 {
		t.Fatalf("%+v (%v), want one read and one waiting", run, err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.content_items WHERE content_id = $1 AND read_reason = 'top'`, ids[0]); n != 1 {
		t.Fatal("the one on the page followed wasn't read")
	}
}
