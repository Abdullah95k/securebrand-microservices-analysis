package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// TestSetFull: runs add to the set and never double; with replace the list is
// the whole of it, and what waits for a key that left goes off the list.
func TestSetFull(t *testing.T) {
	s, ctx := testStore(t), context.Background()
	set := func(replace bool, want FullChange, keys ...FullKey) {
		t.Helper()
		if c, err := s.SetFull(ctx, keys, replace); err != nil || c != want {
			t.Fatalf("%+v (%v), want %+v", c, err, want)
		}
	}
	page, post, other := FullKey{FullAccount, "fb:account:1"}, FullKey{FullPost, "tt:post:1"}, FullKey{FullPost, "tt:post:2"}
	set(false, FullChange{Added: 2, Accounts: 1, Posts: 1}, page, post, page)
	set(false, FullChange{Added: 1, There: 1, Accounts: 1, Posts: 2}, post, other)
	for id, of := range map[string][2]string{"fb:comment:1": {page.Key, "fb:post:9"}, "tt:comment:1": {"tt:account:5", post.Key}, "tt:comment:2": {"tt:account:5", other.Key}} {
		if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.full_read_waiting (content_id, source_id, post_id, created_at) VALUES ($1, $2, $3, now())`, id, of[0], of[1]); err != nil {
			t.Fatal(err)
		}
	}
	set(true, FullChange{There: 1, Removed: 2, Posts: 1}, other)
	if n := count(t, s, `SELECT count(*) FROM analysis.full_read_waiting WHERE content_id = 'tt:comment:2'`); n != 1 || count(t, s, `SELECT count(*) FROM analysis.full_read_waiting`) != 1 {
		t.Fatal("the list doesn't hold the comments of the key that stayed alone")
	}
	set(true, FullChange{Removed: 1})
	if keys, err := s.FullSet(ctx); err != nil || len(keys) != 0 {
		t.Fatalf("an emptied set holds %d keys (%v)", len(keys), err)
	}
}

// TestFullOwnPages: with the setting the pages an organisation lists as its own
// belong to the set while it lists them, those it only watches and those of a
// closed one don't; the comments of a page that left go off the list.
func TestFullOwnPages(t *testing.T) {
	s, ctx := testStore(t), context.Background()
	list := func(client, event string, closed bool, roles map[string]string) {
		t.Helper()
		set := ClientSet{ClientID: client, EventID: event, SentAt: time.Now(), Closed: closed}
		for id, role := range roles {
			set.Accounts = append(set.Accounts, PortalAccount{ID: id, Role: role})
		}
		if _, err := s.StoreClientSet(ctx, set, false); err != nil {
			t.Fatal(err)
		}
	}
	one, two := "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	list(one, "e1", false, map[string]string{"fb:account:1": PortalOwn, "ig:account:2": PortalOwn, "tt:account:3": PortalWatched})
	list(two, "e2", false, map[string]string{"fb:account:1": PortalOwn, "yt:account:4": PortalOwn, "ig:account:2": PortalWatched})
	if _, err := s.SetFull(ctx, []FullKey{{FullAccount, "ig:account:2"}, {FullPost, "tt:post:9"}}, false); err != nil {
		t.Fatal(err)
	}
	check := func(own bool, want string, wantSources int) {
		t.Helper()
		s.FullOwn = own
		keys, err := s.FullSet(ctx)
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(keys)
		if got := strings.Join(keys, " "); got != want {
			t.Errorf("own pages %v: %s", own, got)
		}
		sources, unknown, err := s.FullSources(ctx)
		if err != nil || len(sources) != wantSources || unknown != 1 {
			t.Errorf("own pages %v: %+v, %d unknown (%v)", own, sources, unknown, err)
		}
		for _, f := range sources {
			if !f.Whole || f.At.IsZero() {
				t.Errorf("own pages %v: %+v", own, f)
			}
		}
	}
	check(false, "ig:account:2 tt:post:9", 1)
	check(true, "fb:account:1 ig:account:2 tt:post:9 yt:account:4", 3)

	for id, of := range map[string][2]string{"fb:comment:1": {"fb:account:1", "fb:post:1"}, "ig:comment:1": {"ig:account:2", "ig:post:1"}, "yt:comment:1": {"yt:account:4", "yt:post:1"},
		"tt:comment:1": {"tt:account:8", "tt:post:9"}} {
		if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.full_read_waiting (content_id, source_id, post_id, created_at) VALUES ($1, $2, $3, now())`, id, of[0], of[1]); err != nil {
			t.Fatal(err)
		}
	}
	leave := func(want int, left string) {
		t.Helper()
		n, err := s.LeaveWaiting(ctx)
		var got string
		if err == nil {
			err = s.DB.QueryRow(ctx, `SELECT coalesce(string_agg(content_id, ' ' ORDER BY content_id), '') FROM analysis.full_read_waiting`).Scan(&got)
		}
		if err != nil || n != want || got != left {
			t.Errorf("%d left, the list holds %q (%v); want %d and %q", n, got, err, want, left)
		}
	}
	leave(0, "fb:comment:1 ig:comment:1 tt:comment:1 yt:comment:1")
	list(two, "e3", true, nil) // closed: its page goes, the other's stays
	check(true, "fb:account:1 ig:account:2 tt:post:9", 2)
	leave(1, "fb:comment:1 ig:comment:1 tt:comment:1")
	// A new list of the team's own leaves the organisations' pages alone.
	if _, err := s.SetFull(ctx, []FullKey{{FullPost, "tt:post:9"}}, true); err != nil {
		t.Fatal(err)
	}
	leave(0, "fb:comment:1 ig:comment:1 tt:comment:1")
	s.FullOwn = false
	leave(2, "tt:comment:1")
}

// TestFullRead follows the set's older comments: found among those set aside
// and those in the queue, queued for the set's own money alone, the newest
// posts first; given their usual place back; and counted at every step.
func TestFullRead(t *testing.T) { bothHolds(t, testFullRead) }

func testFullRead(t *testing.T, s *Store) {
	ctx := context.Background()
	s.CommentShare, s.CommentTop, s.ShortHolds, s.NewestFirst, s.OldFirst = 0.10, 3, true, true, 0
	const page, big = "fb:account:1", "fb:account:2" // all of page; one post of big
	now := time.Now().UTC().Truncate(time.Second)
	day := func(n int) time.Time { return now.AddDate(0, 0, -n) }
	aside, drawn := sampleIDs("fb", false, 12), sampleIDs("fb", true, 4)
	item := func(id, kind, source, post string, at time.Time) *core.Item {
		it := &core.Item{ContentID: id, Platform: "facebook", Kind: kind, SourceID: source, ThreadID: post, AuthorKey: []byte(id),
			CreatedAt: at, ObservedAt: at, Text: "نص " + id, Status: core.StatusVisible, Version: 1}
		if kind != core.KindPost {
			it.ParentID, it.ObservedAt = post, now
		}
		return it
	}
	comment := func(id, source, post string, at time.Time) *core.Item {
		return item(id, core.KindComment, source, post, at)
	}
	empty := comment(aside[7], page, "fb:post:1", day(9))
	empty.Text = " "
	gone := comment(aside[8], page, "fb:post:1", day(9))
	gone.Status = core.StatusDeleted
	plan := func(it *core.Item) Plan {
		pl := Plan{Route: core.RouteComment, Lane: core.LaneBatch, Priority: core.PriorityHistory}
		if it.Kind == core.KindPost {
			pl.Route, pl.Read = core.RoutePost, core.ReadPost
		} else if now.Sub(it.CreatedAt) < 72*time.Hour {
			pl.Priority = core.PriorityNormal
		}
		return pl
	}
	ingest := func(plan Planner, items ...*core.Item) {
		t.Helper()
		if _, err := s.Ingest(ctx, items, plan); err != nil {
			t.Fatal(err)
		}
	}
	ingest(plan,
		item("fb:post:1", core.KindPost, page, "fb:post:1", day(10)), item("fb:post:2", core.KindPost, page, "fb:post:2", day(20)),
		item("fb:post:3", core.KindPost, big, "fb:post:3", day(8)), item("fb:post:4", core.KindPost, big, "fb:post:4", day(8)),
		comment(aside[0], page, "fb:post:1", day(9)), comment(aside[1], page, "fb:post:1", day(6)), comment(aside[2], page, "fb:post:2", day(7)),
		comment(aside[3], page, "fb:post:2", day(40)), // too old
		comment(aside[4], big, "fb:post:3", day(5)), comment(aside[5], big, "fb:post:4", day(5)),
		comment(aside[6], page, "fb:post:1", day(1)), empty,
		comment(drawn[0], page, "fb:post:1", day(9)), comment(drawn[1], page, "fb:post:2", day(1)), comment(drawn[2], big, "fb:post:4", day(9)))
	ingest(plan, gone)
	if c, err := s.SetFull(ctx, []FullKey{{FullAccount, page}, {FullPost, "fb:post:3"}, {FullPost, "fb:post:77"}}, false); err != nil || c.Added != 3 {
		t.Fatalf("%+v (%v)", c, err)
	}
	sources, unknown, err := s.FullSources(ctx)
	if err != nil || unknown != 1 || len(sources) != 2 || !sources[0].Whole || sources[1].Whole || len(sources[1].Posts) != 1 {
		t.Fatalf("%+v, %d unknown (%v)", sources, unknown, err)
	}
	since := day(30)
	counts := func(want FullCount) {
		t.Helper()
		by := map[string]*FullCount{}
		for _, f := range sources {
			if err := s.CountFull(ctx, f, since, 72*time.Hour, FullPacking{Items: 2, Chars: 12000}, by); err != nil {
				t.Fatal(err)
			}
		}
		if len(by) != 1 || *by["facebook"] != want {
			t.Fatalf("count %+v, want %+v", by["facebook"], want)
		}
	}
	// Set aside: aside[0], [1], [2], [4] and [6] (of the last 24 hours, new);
	// far back: drawn[0] and the posts 1, 2 and 3; drawn[1] is read anyway.
	// Post 1 has 4 of them, so 2 requests of 2.
	counts(FullCount{Queued: 1, Aside: 5, Behind: 1, Posts: 3, Requests: 4, OldPosts: 3, Day: 1, DayRequests: 1})

	search := func(pays bool) (sum FullSearch) {
		t.Helper()
		for _, f := range sources {
			r, err := s.SearchFull(ctx, f, since, pays)
			if err != nil || !r.Done {
				t.Fatalf("%+v (%v)", r, err)
			}
			sum.Aside, sum.Moved, sum.Raised = sum.Aside+r.Aside, sum.Moved+r.Moved, sum.Raised+r.Raised
		}
		return sum
	}
	// Without money the old ones in the queue stay; the new drawn one goes
	// before the sample.
	if r := search(false); r != (FullSearch{Aside: 5, Raised: 1}) {
		t.Fatalf("without money: %+v", r)
	}
	if n := count(t, s, `SELECT priority FROM analysis.analysis_queue WHERE content_id = $1`, drawn[1]); n != core.PriorityNormal {
		t.Fatalf("a new comment of the set waits at priority %d", n)
	}
	if r := search(true); r != (FullSearch{Moved: 4}) {
		t.Fatalf("with money: %+v", r)
	}

	read := func(most, want int, more bool) {
		t.Helper()
		if n, m, err := s.ReadFull(ctx, since, most, plan); err != nil || n != want || m != more {
			t.Fatalf("read %d, more %v (%v); want %d, %v", n, m, err, want, more)
		}
	}
	// Post 1 has the newest one, so its comments come first, together.
	read(3, 3, true)
	for i, want := range []int{1, 1, 0, 0, 0, 0, 1} {
		if n := count(t, s, `SELECT count(*) FROM analysis.analysis_queue WHERE content_id = $1 AND old_order = $2 AND priority = $3`, aside[i], core.OldFull, core.PriorityHistory); n != want {
			t.Errorf("comment %d: %d in the queue, want %d", i, n, want)
		}
	}
	read(100, 2, true)
	read(100, 0, false)
	if n := count(t, s, `SELECT count(*) FROM analysis.content_items WHERE read_reason = 'hot'`); n != 5 {
		t.Fatalf("%d comments read as hot, want 5", n)
	}
	if a, q, err := s.FullWaiting(ctx); err != nil || a != 0 || q != 9 {
		t.Fatalf("%d aside, %d queued (%v), want 0 and 9", a, q, err)
	}
	counts(FullCount{Queued: 1, Behind: 6, Posts: 3, Requests: 4, OldPosts: 3})

	// No other claim takes them, not even to fill a request of their post.
	taken := func(cs []Claimed) (full int) {
		for _, c := range cs {
			if count(t, s, `SELECT old_order FROM analysis.analysis_queue WHERE content_id = $1`, c.Item.ContentID) == core.OldFull {
				full++
			}
		}
		return full
	}
	cs, err := s.ClaimShared(ctx, core.LaneBatch, core.RouteComment, 100, time.Minute, 0)
	if err != nil || len(cs) != 2 || taken(cs) != 0 {
		t.Fatalf("a usual round claimed %d, %d of the set's (%v)", len(cs), taken(cs), err)
	}
	if more, err := s.ClaimThreads(ctx, core.LaneBatch, core.RouteComment, []string{"fb:post:1"}, []int{10}, 10, time.Minute, 7); err != nil || len(more) != 0 {
		t.Fatalf("a usual round filled its request with %d of the set's (%v)", len(more), err)
	}
	freeAll(t, s)
	fctx, cs, err := s.ClaimFull(ctx, core.RouteComment, 2, time.Minute)
	if err != nil || len(cs) != 2 || taken(cs) != 2 || cs[0].Item.ContentID != aside[6] {
		t.Fatalf("the set's round claimed %d, %d of its own (%v)", len(cs), taken(cs), err)
	}
	if more, err := s.ClaimThreads(fctx, core.LaneBatch, core.RouteComment, []string{"fb:post:1", "fb:post:2"}, []int{10, 10}, 10, time.Minute, 7); err != nil || len(more) != 4 || taken(more) != 4 {
		t.Fatalf("the set's round filled its requests with %d, %d of its own (%v)", len(more), taken(more), err)
	}
	if _, cs, err = s.ClaimFull(ctx, core.RoutePost, 10, time.Minute); err != nil || len(cs) != 3 {
		t.Fatalf("the set's round claimed %d posts (%v)", len(cs), err)
	}
	freeAll(t, s)

	// Its money is off: each has an old item's place again.
	if n, err := s.LeaveFull(ctx, 4); err != nil || n != 4 {
		t.Fatalf("%d left (%v)", n, err)
	}
	if err := s.ForgetFull(ctx); err != nil {
		t.Fatal(err)
	}
	for order, want := range map[int]int{core.OldFull: 0, core.OldPost: 4, core.OldSample: 2, core.OldComment: 5} {
		if n := count(t, s, `SELECT count(*) FROM analysis.analysis_queue WHERE priority = 3 AND old_order = $1`, order); n != want {
			t.Errorf("%d in place %d, want %d", n, order, want)
		}
	}
}

// TestFullAsItComes: an old comment of the set goes on the list as it comes,
// a new one is read, and waits for others of its post like the top ones.
func TestFullAsItComes(t *testing.T) {
	s, ctx := testStore(t), context.Background()
	s.CommentShare, s.CommentTop, s.ShortHolds, s.CompanyWait = 0.10, 3, true, 6*time.Hour
	ids, now := sampleIDs("tt", false, 3), time.Now().UTC()
	item := func(id string, at time.Time) *core.Item {
		return &core.Item{ContentID: id, Platform: "tiktok", Kind: core.KindComment, SourceID: "tt:account:1", ThreadID: "tt:post:1", ParentID: "tt:post:1",
			AuthorKey: []byte(id), CreatedAt: at, ObservedAt: now, Text: "نص", Status: core.StatusVisible, Version: 1}
	}
	plan := func(it *core.Item) Plan {
		pl := Plan{Route: core.RouteComment, Lane: core.LaneBatch, Priority: core.PriorityNormal, Read: core.ReadHot, Full: true}
		if now.Sub(it.CreatedAt) > 72*time.Hour {
			pl.Priority, pl.Read = core.PriorityHistory, ""
		}
		return pl
	}
	if _, err := s.Ingest(ctx, []*core.Item{item(ids[0], now), item(ids[1], now.AddDate(0, 0, -9))}, plan); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.analysis_queue WHERE content_id = $1 AND priority = $2 AND not_before > now() + interval '5 hours'`, ids[0], core.PriorityNormal); n != 1 {
		t.Error("the new comment isn't read, or doesn't wait for company")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.full_read_waiting WHERE content_id = $1`, ids[1]); n != 1 || count(t, s, `SELECT count(*) FROM analysis.analysis_queue`) != 1 {
		t.Error("the old comment isn't on the list alone")
	}
	// Deleted meanwhile, it leaves the list unread.
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.comment_holds SET status = 'deleted'`); err != nil {
		t.Fatal(err)
	}
	if n, _, err := s.ReadFull(ctx, now.AddDate(0, 0, -30), 10, plan); err != nil || n != 0 || count(t, s, `SELECT count(*) FROM analysis.full_read_waiting`) != 0 {
		t.Errorf("%d read (%v) of a deleted comment, or it stays on the list", n, err)
	}
}

// TestFullNamesNobody: an error about the set carries no key of it.
func TestFullNamesNobody(t *testing.T) {
	s := testStore(t)
	_, err := s.SetFull(context.Background(), []FullKey{{"nobody", "fb:account:secret"}}, false)
	if err == nil || strings.Contains(err.Error()+fmt.Sprintf("%+v", err), "secret") {
		t.Fatalf("%v", err)
	}
}
