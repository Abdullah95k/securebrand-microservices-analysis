package store

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
)

// What the portal's organisation sets would cost to read (D-102): counts
// only, never a page ID. A set's pages count as their organisation lists
// them now (rows not marked removed, organisation not closed), whether or
// not analysis.client_sources.apply is on. Comments a day are averaged only
// over the whole days the comment network covers (from the first whole day
// after analysis.audience_since): with none, they are not measured yet.

// SourcesCounts is what a list of pages adds up to over the window.
type SourcesCounts struct {
	Pages int // pages listed
	// NotCollected: of them, pages with nothing in our data at all (no item
	// stored, no comment network row, ever kept): most likely no collector
	// collects them yet, so their 0 posts and comments say nothing.
	NotCollected   int
	WithComments   int     // of them, with a comment on the days covered
	Ours           int     // of them, sources our team monitors already (sources monitor)
	CommentsPerDay float64 // comments a day, from the comment network (every comment, read or not); 0 while CommentDays is 0
	PostsPerDay    float64 // posts a day stored
	USDPerDay      float64 // the estimated AI cost a day at real-time prices (posts only while CommentDays is 0)
}

// OrgSourcesCounts is one organisation's counts, by its ID.
type OrgSourcesCounts struct {
	ClientID string
	SourcesCounts
}

// RouteCost is a route's estimated cost per item at real-time prices.
type RouteCost struct {
	Route      string
	USDPerItem float64
	// Basis: "real-time" (measured on real-time requests), "2x batch"
	// (no real-time request measured: twice the measured batch figure), or
	// "none" (nothing measured: 0).
	Basis string
}

// ClientSourcesReport is the report on the portal's organisation sets.
type ClientSourcesReport struct {
	From, To time.Time // the window: whole days, To excluded
	Days     int
	// The comments' days: the whole days of the window the comment network
	// covers, from CommentsFrom to To. CommentDays 0: comments not measured
	// yet (the network has no whole day, or isn't on).
	CommentsFrom time.Time
	CommentDays  int
	CostDays     int // the days the cost per item was measured over
	Orgs         []OrgSourcesCounts
	Total        SourcesCounts // pages listed by several organisations count once
	Routes       []RouteCost   // comment, post, escalation
	Escalated    float64       // the share of comment and post items also sent to escalation
	PerComment   float64       // the estimated cost of one comment, escalation share included
	PerPost      float64
	Measured     time.Time // when the cost was measured
	MeasureFrom  time.Time
}

// Routes whose cost the estimate counts: a client source's posts and
// comments are read in real time, and a share of them is escalated.
const (
	reportRouteComment    = "comment"
	reportRoutePost       = "post"
	reportRouteEscalation = "escalation"
)

// ClientSourcesReport counts the pages the portal's organisations list,
// over the last days whole days (to the start of today), and estimates
// their AI cost a day at real-time prices from the last costDays of
// provider requests.
func (s *Store) ClientSourcesReport(ctx context.Context, now time.Time, days, costDays int) (ClientSourcesReport, error) {
	if days < 1 || costDays < 1 {
		return ClientSourcesReport{}, fmt.Errorf("client sources report: days and cost days must be at least 1")
	}
	to := s.DayStart(now)
	r := ClientSourcesReport{From: to.AddDate(0, 0, -days), To: to, Days: days, CostDays: costDays, Measured: now,
		MeasureFrom: now.AddDate(0, 0, -costDays)}
	var err error
	if err = s.reportCosts(ctx, &r); err != nil {
		return r, err
	}
	if err = s.reportCoverage(ctx, &r); err != nil {
		return r, err
	}
	// Each organisation's pages, and every source ID each counts under.
	rows, err := s.DB.Query(ctx, `SELECT ps.client_id, ps.account_id FROM analysis.portal_sources ps
		JOIN analysis.portal_clients pc USING (client_id)
		WHERE ps.removed_at IS NULL AND NOT pc.closed AND pc.event_id <> ''`)
	if err != nil {
		return r, fmt.Errorf("client sources report: %w", err)
	}
	type listed struct{ client, account string }
	lists, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (listed, error) {
		var l listed
		return l, row.Scan(&l.client, &l.account)
	})
	if err != nil {
		return r, fmt.Errorf("client sources report: %w", err)
	}
	accountOf := map[string]string{} // source ID: the page as listed
	var ids []string
	for _, l := range lists {
		if _, seen := accountOf[l.account]; seen {
			continue
		}
		for _, id := range PortalSourceIDs(l.account) {
			accountOf[id] = l.account
			ids = append(ids, id)
		}
	}
	type page struct {
		comments, posts int64
		ours, collected bool
	}
	pages := map[string]*page{}
	for _, l := range lists {
		pages[l.account] = &page{}
	}
	if len(ids) > 0 && r.CommentDays > 0 {
		// Comments, from the comment network, on the days it covers.
		rows, err := s.DB.Query(ctx, `SELECT an.account_id, count(*) FROM analysis.audience_comments c
			JOIN analysis.account_numbers an ON an.num = c.owner
			WHERE an.account_id = ANY($1) AND c.day >= $2::date AND c.day < $3::date GROUP BY an.account_id`,
			ids, r.CommentsFrom.Format(time.DateOnly), r.To.Format(time.DateOnly))
		if err != nil {
			return r, fmt.Errorf("client sources report: comments: %w", err)
		}
		if err := forCounts(rows, func(id string, n int64) { pages[accountOf[id]].comments += n }); err != nil {
			return r, fmt.Errorf("client sources report: comments: %w", err)
		}
	}
	if len(ids) > 0 {
		// Posts stored.
		rows, err := s.DB.Query(ctx, `SELECT source_id, count(*) FROM analysis.content_items
			WHERE kind = 'post' AND source_id = ANY($1) AND created_at >= $2 AND created_at < $3 GROUP BY source_id`,
			ids, r.From, r.To)
		if err != nil {
			return r, fmt.Errorf("client sources report: posts: %w", err)
		}
		if err := forCounts(rows, func(id string, n int64) { pages[accountOf[id]].posts += n }); err != nil {
			return r, fmt.Errorf("client sources report: posts: %w", err)
		}
		// Our team's sources already.
		rows, err = s.DB.Query(ctx, `SELECT source_id, count(*) FROM analysis.client_sources
			WHERE managed_by IS NULL AND source_id = ANY($1) GROUP BY source_id`, ids)
		if err != nil {
			return r, fmt.Errorf("client sources report: ours: %w", err)
		}
		if err := forCounts(rows, func(id string, _ int64) { pages[accountOf[id]].ours = true }); err != nil {
			return r, fmt.Errorf("client sources report: ours: %w", err)
		}
		// Anything of the page in our data, ever kept: an item stored, or a
		// comment network row (by day, or rolled into months).
		rows, err = s.DB.Query(ctx, `SELECT x, 1::bigint FROM unnest($1::text[]) x
			WHERE EXISTS (SELECT 1 FROM analysis.content_items ci WHERE ci.source_id = x)
			   OR EXISTS (SELECT 1 FROM analysis.account_numbers an WHERE an.account_id = x
					AND (EXISTS (SELECT 1 FROM analysis.audience_comments c WHERE c.owner = an.num)
					  OR EXISTS (SELECT 1 FROM analysis.audience_monthly m WHERE m.owner = an.num)))`, ids)
		if err != nil {
			return r, fmt.Errorf("client sources report: collected: %w", err)
		}
		if err := forCounts(rows, func(id string, _ int64) { pages[accountOf[id]].collected = true }); err != nil {
			return r, fmt.Errorf("client sources report: collected: %w", err)
		}
	}
	add := func(c *SourcesCounts, p *page) {
		c.Pages++
		if !p.collected {
			c.NotCollected++
		}
		if p.comments > 0 {
			c.WithComments++
		}
		if p.ours {
			c.Ours++
		}
		if r.CommentDays > 0 {
			c.CommentsPerDay += float64(p.comments) / float64(r.CommentDays)
		}
		c.PostsPerDay += float64(p.posts) / float64(days)
	}
	cost := func(c *SourcesCounts) { c.USDPerDay = c.CommentsPerDay*r.PerComment + c.PostsPerDay*r.PerPost }
	orgs := map[string]*SourcesCounts{}
	for _, l := range lists {
		if orgs[l.client] == nil {
			orgs[l.client] = &SourcesCounts{}
		}
		add(orgs[l.client], pages[l.account])
	}
	for _, p := range pages {
		add(&r.Total, p)
	}
	cost(&r.Total)
	for id, c := range orgs {
		cost(c)
		r.Orgs = append(r.Orgs, OrgSourcesCounts{ClientID: id, SourcesCounts: *c})
	}
	sort.Slice(r.Orgs, func(i, j int) bool { return r.Orgs[i].ClientID < r.Orgs[j].ClientID })
	return r, nil
}

// reportCoverage finds the whole days of the window the comment network
// covers: from the first whole day after it started recording
// (analysis.audience_since), and not before its oldest day still kept
// (older rows are rolled into months).
func (s *Store) reportCoverage(ctx context.Context, r *ClientSourcesReport) error {
	r.CommentsFrom = r.To
	var since *time.Time
	var oldest *time.Time
	err := s.DB.QueryRow(ctx, `SELECT (SELECT since FROM analysis.audience_since),
		(SELECT min(day)::timestamp FROM analysis.audience_comments)`).Scan(&since, &oldest)
	if err != nil {
		return fmt.Errorf("client sources report: comment network: %w", err)
	}
	if since == nil || oldest == nil {
		return nil
	}
	from := s.DayStart(*since)
	if from.Before(*since) {
		from = from.AddDate(0, 0, 1) // the day it started isn't whole
	}
	if o := time.Date(oldest.Year(), oldest.Month(), oldest.Day(), 0, 0, 0, 0, s.Loc); o.After(from) {
		from = o
	}
	if from.Before(r.From) {
		from = r.From
	}
	if !from.Before(r.To) {
		return nil
	}
	r.CommentsFrom = from
	for d := from; d.Before(r.To); d = d.AddDate(0, 0, 1) {
		r.CommentDays++
	}
	return nil
}

// forCounts reads (ID, count) rows.
func forCounts(rows pgx.Rows, fn func(id string, n int64)) error {
	var id string
	var n int64
	_, err := pgx.ForEachRow(rows, []any{&id, &n}, func() error {
		fn(id, n)
		return nil
	})
	return err
}

// reportCosts measures each route's cost per item at real-time prices over
// the cost window: the real-time requests' cost over their items, else
// twice the batch requests' (no batch discount), and the share of comment
// and post items escalated.
func (s *Store) reportCosts(ctx context.Context, r *ClientSourcesReport) error {
	rows, err := s.DB.Query(ctx, `SELECT route, batch_id IS NULL, sum(cost_usd)::float8, sum(items)
		FROM analysis.provider_requests
		WHERE created_at >= $1 AND created_at < $2 AND status = 'done' AND cost_usd IS NOT NULL AND items > 0
			AND route = ANY($3) AND NOT fallback
		GROUP BY 1, 2`, r.MeasureFrom, r.Measured, []string{reportRouteComment, reportRoutePost, reportRouteEscalation})
	if err != nil {
		return fmt.Errorf("client sources report: costs: %w", err)
	}
	type m struct{ usd, items float64 }
	rt, batch := map[string]m{}, map[string]m{}
	var route string
	var realtime bool
	var usd float64
	var items int64
	if _, err := pgx.ForEachRow(rows, []any{&route, &realtime, &usd, &items}, func() error {
		if realtime {
			rt[route] = m{usd, float64(items)}
		} else {
			batch[route] = m{usd, float64(items)}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("client sources report: costs: %w", err)
	}
	per := map[string]float64{}
	for _, name := range []string{reportRouteComment, reportRoutePost, reportRouteEscalation} {
		c := RouteCost{Route: name, Basis: "none"}
		switch {
		case rt[name].items > 0:
			c.USDPerItem, c.Basis = rt[name].usd/rt[name].items, "real-time"
		case batch[name].items > 0:
			c.USDPerItem, c.Basis = 2*batch[name].usd/batch[name].items, "2x batch"
		}
		per[name] = c.USDPerItem
		r.Routes = append(r.Routes, c)
	}
	base := rt[reportRouteComment].items + batch[reportRouteComment].items + rt[reportRoutePost].items + batch[reportRoutePost].items
	if base > 0 {
		r.Escalated = (rt[reportRouteEscalation].items + batch[reportRouteEscalation].items) / base
	}
	r.PerComment = per[reportRouteComment] + r.Escalated*per[reportRouteEscalation]
	r.PerPost = per[reportRoutePost] + r.Escalated*per[reportRouteEscalation]
	return nil
}
