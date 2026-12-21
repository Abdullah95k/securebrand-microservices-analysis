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
	r := store.ClientSourcesReport{From: to.AddDate(0, 0, -30), To: to, Days: 30, CostDays: 7,
		Measured: time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC), MeasureFrom: time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC),
		Routes: []store.RouteCost{{Route: "comment", USDPerItem: 0.001, Basis: "real-time"},
			{Route: "post", USDPerItem: 0.002, Basis: "2x batch"}, {Route: "escalation", Basis: "none"}},
		Escalated: 0.075, PerComment: 0.0025, PerPost: 0.0035}
	var b strings.Builder
	if err := printClientSources(&b, r); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{"30 whole days, 2026-11-21 to 2026-12-21", "measured over 7 days (2026-12-14 09:00 to 2026-12-21 09:00 UTC)",
		"comment  0.001000  real-time", "post  0.002000   2x batch", "escalated: 7.5%", "a comment ≈ $0.002500, a post ≈ $0.003500",
		"no organisation lists a page"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}

	r.Orgs = []store.OrgSourcesCounts{{ClientID: "org-a", SourcesCounts: store.SourcesCounts{Pages: 3, WithComments: 2, Ours: 1,
		CommentsPerDay: 2.5, PostsPerDay: 0.2, USDPerDay: 0.00695}}}
	r.Total = store.SourcesCounts{Pages: 3, WithComments: 2, Ours: 1, CommentsPerDay: 2.5, PostsPerDay: 0.2, USDPerDay: 0.00695}
	b.Reset()
	if err := printClientSources(&b, r); err != nil {
		t.Fatal(err)
	}
	out = b.String()
	for _, want := range []string{"organisation  pages  with comments  ours  comments/day  posts/day  $/day",
		"org-a      3              2     1           2.5        0.2   0.01", "total (a page once)      3", "ours: pages our team monitors"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}
