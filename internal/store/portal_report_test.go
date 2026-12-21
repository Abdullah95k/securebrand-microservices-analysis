package store

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// TestClientSourcesReport: pages count as their organisations list them now
// (a page dropped, or a closed organisation's, not at all; a page listed by
// two counts once in the total); a Facebook page's comments and posts count
// under both its IDs; only whole days in the window count; ours are our
// team's sources, not the portal's applied rows; each route's cost per item
// is the real-time figure, else twice the batch one, and escalation adds
// its share.
func TestClientSourcesReport(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, s.Loc)
	if err := s.EnsureWindow(ctx, now, 2, 1); err != nil {
		t.Fatal(err)
	}

	// Nothing listed yet: zero, and the routes still measured.
	r, err := s.ClientSourcesReport(ctx, now, 30, 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Orgs) != 0 || r.Total != (SourcesCounts{}) || len(r.Routes) != 3 || r.Routes[0].Basis != "none" || r.CommentDays != 0 {
		t.Fatalf("empty: %+v", r)
	}

	const (
		orgA = portalClient
		orgB = "00000000-0000-4000-8000-0000000000bb"
		orgC = "00000000-0000-4000-8000-0000000000cc"
	)
	set := func(client, event string, closed bool, accounts ...string) ClientSet {
		c := portalSet(event, accounts...)
		c.ClientID, c.Closed = client, closed
		return c
	}
	if _, _, err := s.SyncPortalSources(ctx, true); err != nil {
		t.Fatal(err)
	}
	for _, c := range []ClientSet{
		set(orgA, "a1", false, "fb:account:1/own", "tt:account:2/watched", "fb:account:3/watched", "fb:account:5/watched"),
		set(orgA, "a2", false, "fb:account:1/own", "tt:account:2/watched", "fb:account:3/watched"), // 5 dropped
		set(orgB, "b1", false, "fb:account:1/watched", "ig:account:4/own"),
		set(orgC, "c1", false, "tt:account:9/own"),
		set(orgC, "c2", true), // closed
	} {
		if _, err := s.StoreClientSet(ctx, c, true); err != nil {
			t.Fatal(err)
		}
	}
	// Our team monitors tt:account:2 already.
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.clients (client_id, name) VALUES ('acme', 'Acme')`); err != nil {
		t.Fatal(err)
	}
	if err := s.MonitorSource(ctx, "acme", "tt:account:2"); err != nil {
		t.Fatal(err)
	}

	// Comments: n on each day from the window's first day.
	var edges []audienceEdge
	key := int64(0)
	comments := func(owner string, from time.Time, days, perDay int) {
		for d := range days {
			for range perDay {
				key++
				edges = append(edges, audienceEdge{key: key, day: from.AddDate(0, 0, d).Format(time.DateOnly), owner: owner,
					commenter: fmt.Sprintf("fb:account:%d", 1000+key), lang: -1})
			}
		}
	}
	first := time.Date(2026, 11, 21, 0, 0, 0, 0, s.Loc)
	comments("fb:page:1", first, 30, 1)    // 30
	comments("fb:account:1", first, 15, 2) // 30 more on the same page
	comments("fb:page:1", now, 1, 5)       // today: not a whole day yet
	comments("fb:page:1", first.AddDate(0, 0, -1), 1, 3)
	comments("fb:page:3", first, 15, 1)    // 15
	comments("ig:account:4", first, 30, 1) // 30
	comments("tt:account:9", first, 30, 3) // a closed organisation's
	comments("fb:page:5", first, 30, 2)    // dropped
	comments("fb:page:777", first, 30, 10) // listed by no one
	if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		_, _, err := insertAudienceEdges(ctx, tx, edges)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// The network started the evening before the window: every day of it
	// is covered.
	since := func(at time.Time) {
		t.Helper()
		if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.audience_since (since) VALUES ($1)
			ON CONFLICT (id) DO UPDATE SET since = EXCLUDED.since`, at); err != nil {
			t.Fatal(err)
		}
	}
	since(first.Add(-3 * time.Hour))

	// Posts stored, and a comment item that isn't one.
	item := func(id, kind, source string, at time.Time) {
		if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.content_items (created_at, content_id, platform, kind, source_id,
			first_seen_at, last_seen_at) VALUES ($1, $2, 'facebook', $3, $4, $1, $1)`, at, id, kind, source); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 6 {
		item(fmt.Sprintf("p1-%d", i), "post", "fb:page:1", first.AddDate(0, 0, 4*i).Add(9*time.Hour))
	}
	item("p1-today", "post", "fb:page:1", now.Add(-time.Hour))
	item("c1-0", "comment", "fb:page:1", first.Add(10*time.Hour))
	for i := range 3 {
		item(fmt.Sprintf("p4-%d", i), "post", "ig:account:4", first.AddDate(0, 0, i+1))
	}

	// Provider requests over the last 7 days.
	req := func(route, batch, status string, fallback bool, items int, usd float64, at time.Time) {
		if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.provider_requests (request_id, batch_id, route, lane, provider, model,
			items, status, fallback, created_at, cost_usd) VALUES ($1, NULLIF($2, ''), $3, 'x', 'p', 'm', $4, $5, $6, $7, $8)`,
			uuid.New(), batch, route, items, status, fallback, at, usd); err != nil {
			t.Fatal(err)
		}
	}
	day := now.Add(-24 * time.Hour)
	req("comment", "", "done", false, 12, 0.012, day)
	req("comment", "", "done", false, 8, 0.008, day.Add(-48*time.Hour))
	req("comment", "b1", "done", false, 10, 0.005, day)
	req("comment", "", "failed", false, 10, 1, day)                 // failed
	req("comment", "", "done", true, 10, 1, day)                    // a fallback provider's
	req("comment", "", "done", false, 10, 1, now.AddDate(0, 0, -8)) // before the window
	req("post", "b2", "done", false, 10, 0.01, day)                 // batch only: twice
	req("escalation", "", "done", false, 3, 0.06, day)
	req("image", "", "done", false, 1, 5, day) // not counted

	r, err = s.ClientSourcesReport(ctx, now, 30, 7)
	if err != nil {
		t.Fatal(err)
	}
	near := func(what string, got, want float64) {
		t.Helper()
		if math.Abs(got-want) > 1e-9 {
			t.Errorf("%s: %v, want %v", what, got, want)
		}
	}
	if !r.From.Equal(first) || !r.To.Equal(s.DayStart(now)) || r.Days != 30 || r.CommentDays != 30 || !r.CommentsFrom.Equal(first) {
		t.Errorf("window: %v to %v, %d days; comments from %v, %d days", r.From, r.To, r.Days, r.CommentsFrom, r.CommentDays)
	}
	want := []RouteCost{{"comment", 0.001, "real-time"}, {"post", 0.002, "2x batch"}, {"escalation", 0.02, "real-time"}}
	if len(r.Routes) != 3 {
		t.Fatalf("routes: %+v", r.Routes)
	}
	for i, w := range want {
		if r.Routes[i].Route != w.Route || r.Routes[i].Basis != w.Basis {
			t.Errorf("route %d: %+v, want %+v", i, r.Routes[i], w)
		}
		near(w.Route, r.Routes[i].USDPerItem, w.USDPerItem)
	}
	// 3 escalated of 12+8+10 comment and 10 post items.
	near("escalated", r.Escalated, 3.0/40)
	near("per comment", r.PerComment, 0.001+0.075*0.02)
	near("per post", r.PerPost, 0.002+0.075*0.02)

	if len(r.Orgs) != 2 || r.Orgs[0].ClientID != orgA || r.Orgs[1].ClientID != orgB {
		t.Fatalf("organisations: %+v", r.Orgs)
	}
	check := func(what string, got SourcesCounts, pages, notCollected, withComments, ours int, commentsPerDay, postsPerDay float64) {
		t.Helper()
		if got.Pages != pages || got.NotCollected != notCollected || got.WithComments != withComments || got.Ours != ours {
			t.Errorf("%s: %+v, want pages %d, not collected %d, with comments %d, ours %d", what, got, pages, notCollected,
				withComments, ours)
		}
		near(what+" comments a day", got.CommentsPerDay, commentsPerDay)
		near(what+" posts a day", got.PostsPerDay, postsPerDay)
		near(what+" $ a day", got.USDPerDay, commentsPerDay*r.PerComment+postsPerDay*r.PerPost)
	}
	// A: pages 1 (60 comments, 6 posts), 2 (nothing collected, ours) and 3 (15).
	check("A", r.Orgs[0].SourcesCounts, 3, 1, 2, 1, 75.0/30, 6.0/30)
	// B: pages 1 and 4 (30 comments, 3 posts).
	check("B", r.Orgs[1].SourcesCounts, 2, 0, 2, 0, 90.0/30, 9.0/30)
	// Page 1 once: 60 + 15 + 30 comments.
	check("total", r.Total, 4, 1, 3, 1, 105.0/30, 9.0/30)

	// Started at 03:00 on the window's 21st day: comments only from the
	// 22nd, averaged over its 9 days; posts still over 30.
	since(first.AddDate(0, 0, 20).Add(3 * time.Hour))
	if r, err = s.ClientSourcesReport(ctx, now, 30, 7); err != nil {
		t.Fatal(err)
	}
	if r.CommentDays != 9 || !r.CommentsFrom.Equal(first.AddDate(0, 0, 21)) {
		t.Fatalf("partly covered: from %v, %d days", r.CommentsFrom, r.CommentDays)
	}
	// Page 1: 9 (fb:account:1's were all before); 3: none; 4: 9.
	check("A partly", r.Orgs[0].SourcesCounts, 3, 1, 1, 1, 9.0/9, 6.0/30)
	check("B partly", r.Orgs[1].SourcesCounts, 2, 0, 2, 0, 18.0/9, 9.0/30)
	check("total partly", r.Total, 4, 1, 2, 1, 18.0/9, 9.0/30)

	// Started today: no whole day covered, so comments aren't measured
	// and the cost is posts only.
	since(now.Add(-time.Hour))
	if r, err = s.ClientSourcesReport(ctx, now, 30, 7); err != nil {
		t.Fatal(err)
	}
	if r.CommentDays != 0 {
		t.Fatalf("started today: %d days", r.CommentDays)
	}
	check("total, not measured", r.Total, 4, 1, 0, 1, 0, 9.0/30)

	// Rows older than the 26th day rolled into months: covered from it.
	since(first.Add(-3 * time.Hour))
	if _, err := s.DB.Exec(ctx, `DELETE FROM analysis.audience_comments WHERE day < $1::date`,
		first.AddDate(0, 0, 25).Format(time.DateOnly)); err != nil {
		t.Fatal(err)
	}
	if r, err = s.ClientSourcesReport(ctx, now, 30, 7); err != nil {
		t.Fatal(err)
	}
	if r.CommentDays != 5 || !r.CommentsFrom.Equal(first.AddDate(0, 0, 25)) {
		t.Fatalf("rolled up: from %v, %d days", r.CommentsFrom, r.CommentDays)
	}

	// No start recorded (the network never ran with this version): not measured.
	if _, err := s.DB.Exec(ctx, `DELETE FROM analysis.audience_since`); err != nil {
		t.Fatal(err)
	}
	if r, err = s.ClientSourcesReport(ctx, now, 30, 7); err != nil || r.CommentDays != 0 {
		t.Fatalf("no start: %d days, %v", r.CommentDays, err)
	}
}
