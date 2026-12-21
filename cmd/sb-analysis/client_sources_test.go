package main

import (
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

func TestPrintClientSources(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Baghdad")
	to := time.Date(2026, 12, 21, 0, 0, 0, 0, loc)
	r := store.ClientSourcesReport{From: to.AddDate(0, 0, -30), To: to, Days: 30, CostDays: 7, CommentsFrom: to,
		Measured: time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC), MeasureFrom: time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC),
		Routes: []store.RouteCost{{Route: "comment", USDPerItem: 0.001, Basis: "real-time"},
			{Route: "post", USDPerItem: 0.002, Basis: "2x batch"}, {Route: "escalation", Basis: "none"}},
		Escalated: 0.075, PerComment: 0.0025, PerPost: 0.0035}
	print := func() string {
		t.Helper()
		var b strings.Builder
		if err := printClientSources(&b, r); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	has := func(out string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(out, w) {
				t.Errorf("missing %q in:\n%s", w, out)
			}
		}
	}
	has(print(), "posts over 30 whole days, 2026-11-21 to 2026-12-21", "comments: not yet measured",
		"measured over 7 days (2026-12-14 09:00 to 2026-12-21 09:00 UTC)", "comment  0.001000  real-time",
		"post  0.002000   2x batch", "escalated: 7.5%", "a comment ≈ $0.002500, a post ≈ $0.003500", "no organisation lists a page")

	// Comments not measured yet: n/a, and $/day is posts only.
	counts := store.SourcesCounts{Pages: 3, NotCollected: 1, WithComments: 0, Ours: 1, PostsPerDay: 0.2, USDPerDay: 0.0007}
	r.Orgs = []store.OrgSourcesCounts{{ClientID: "org-a", SourcesCounts: counts}}
	r.Total = counts
	out := print()
	has(out, "organisation  pages  no collection yet  with comments  ours  comments/day  posts/day  $/day (posts only)",
		"org-a      3                  1            n/a     1           n/a        0.2                0.00",
		"no collection yet: pages with nothing in our data", "ours: pages our team monitors")

	// Covered for 9 days.
	r.CommentDays, r.CommentsFrom = 9, to.AddDate(0, 0, -9)
	counts = store.SourcesCounts{Pages: 3, NotCollected: 1, WithComments: 2, Ours: 1, CommentsPerDay: 2.5, PostsPerDay: 0.2,
		USDPerDay: 0.00695}
	r.Orgs[0].SourcesCounts, r.Total = counts, counts
	out = print()
	has(out, "comments over 9 of the 30 days, from 2026-12-12", "posts/day  $/day\n",
		"org-a      3                  1              2     1           2.5        0.2   0.01", "total (a page once)      3")
	if strings.Contains(out, "not yet measured") || strings.Contains(out, "n/a") {
		t.Errorf("measured, yet:\n%s", out)
	}
}
