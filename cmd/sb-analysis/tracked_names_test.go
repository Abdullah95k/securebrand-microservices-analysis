package main

import (
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

func TestPrintTrackedNames(t *testing.T) {
	print := func(r store.NamesReport, limit int, share float64) string {
		t.Helper()
		var b strings.Builder
		if err := printTrackedNames(&b, r, limit, share); err != nil {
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
	has(print(store.NamesReport{}, 50, 0), "no set of names has come yet")

	to := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	checked := store.NameTotals{Comments: 50_000, Named: 2_000, Extra: 1_500}
	r := store.NamesReport{From: to.AddDate(0, 0, -7), To: to, CostDays: 7, PerComment: 0.0002,
		Set: store.NameSetState{EventID: "e7", SentAt: to, Names: 3, Before: 4, Lost: 1, Checked: checked},
		Lines: []store.NameLine{
			{Place: 0, Checked: store.NameTotals{Comments: 50_000, Named: 100, Extra: 90}},
			{Place: 1, Checked: store.NameTotals{Comments: 50_000}},
			{Place: 2, Checked: store.NameTotals{Comments: 50_000, Named: 1_900, Extra: 1_410}},
		}}
	out := print(r, 50, 0)
	has(out, "record e7, sent 2026-12-22 00:00 UTC: 3 names (before: 4; gone: 1)", "a comment cost $0.000200",
		"no whole day counted yet between 2026-12-15 and 2026-12-22",
		"latest stored     50000         2000  4.00%   1500  0.30", "of each 100,000    100000         4000  4.00%   3000  0.60",
		"2 of 3 names found in a comment, 1 of them in more than 1%",
		"2  3.800%    50000     1900   1410  over 1%", "0  0.200%    50000      100     90")
	if strings.Index(out, "3.800%") > strings.Index(out, "0.200%") || strings.Contains(out, "a day") {
		t.Errorf("order, or a day not counted:\n%s", out)
	}
	if out = print(r, 1, 0); strings.Contains(out, "0.200%") {
		t.Errorf("more than one name:\n%s", out)
	}

	// Whole days counted, too few comments yet to judge by them, no price.
	r.Days, r.Total, r.PerComment = 2, store.NameTotals{Comments: 9_000, Named: 90, Extra: 60}, 0
	r.Lines = []store.NameLine{{Place: 0, Daily: store.NameTotals{Comments: 9_000, Named: 90, Extra: 60}}}
	has(print(r, 50, 0), "what a comment costs is not measured", "a day      4500           45  1.00%     30  n/a",
		"a day: over 2 whole days", "1.000%     9000       90     60  too few comments to tell")

	r.PerComment, r.CostDays = 0.0001, 0
	has(print(r, 50, 0), "a comment is taken to cost $0.000100 (--price): none was measured", "a day      4500           45  1.00%     30  0.00")
	r.CostDays = 7

	// Over texts given: only what the sample would read is known.
	r.PerComment = 0.0002
	r.Set.Checked = store.NameTotals{Comments: 20_000, Named: 400}
	r.Days, r.Total = 0, store.NameTotals{}
	r.Lines = []store.NameLine{{Place: 0, Checked: store.NameTotals{Comments: 20_000, Named: 400}}}
	has(print(r, 50, 0.10), "counted over the texts given; extra: those outside the sample, which reads 10% of all comments",
		"the texts given     20000          400  2.00%    360  0.07", "over 1%")
}
