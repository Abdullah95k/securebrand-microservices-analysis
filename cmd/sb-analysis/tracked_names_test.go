package main

import (
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

func TestPrintTrackedNames(t *testing.T) {
	daily := int64(0)
	print := func(r store.NamesReport, limit int, texts *countedTexts) string {
		t.Helper()
		var b strings.Builder
		if err := printTrackedNames(&b, r, limit, texts, daily); err != nil {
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
	has(print(store.NamesReport{}, 50, nil), "no set of names has come yet")

	to := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	checked := store.NameTotals{Comments: 50_000, Named: 2_000, Extra: 1_500}
	r := store.NamesReport{From: to.AddDate(0, 0, -7), To: to, CostDays: 7, PerComment: 0.0002,
		Set: store.NameSetState{EventID: "e7", SentAt: to, Names: 3, Before: 4, Lost: 1, Checked: checked},
		Lines: []store.NameLine{
			{Place: 0, Checked: store.NameTotals{Comments: 50_000, Named: 100, Extra: 90}},
			{Place: 1, Checked: store.NameTotals{Comments: 50_000}},
			{Place: 2, Checked: store.NameTotals{Comments: 50_000, Named: 1_900, Extra: 1_410}},
		}}
	out := print(r, 50, nil)
	has(out, "record e7, sent 2026-12-22 00:00 UTC: 3 names (before: 4; gone: 1)", "a comment cost $0.000200",
		"no whole day counted yet between 2026-12-15 and 2026-12-22",
		"latest stored     50000         2000  4.00%   1500  0.30", "of each 100,000    100000         4000  4.00%   3000  0.60",
		"2 of 3 names found in a comment, 1 of them in more than 1%",
		"2  3.800%    50000     1900   1410  over 1%", "0  0.200%    50000      100     90")
	if strings.Index(out, "3.800%") > strings.Index(out, "0.200%") || strings.Contains(out, "a day") {
		t.Errorf("order, or a day not counted:\n%s", out)
	}
	if out = print(r, 1, nil); strings.Contains(out, "0.200%") {
		t.Errorf("more than one name:\n%s", out)
	}

	// Whole days counted, too few comments yet to judge by them, no price.
	r.Days, r.Total, r.PerComment = 2, store.NameTotals{Comments: 9_000, Named: 90, Extra: 60}, 0
	r.Lines = []store.NameLine{{Place: 0, Daily: store.NameTotals{Comments: 9_000, Named: 90, Extra: 60}}}
	has(print(r, 50, nil), "what a comment costs is not measured", "a day      4500           45  1.00%     30  n/a",
		"a day: over 2 whole days", "1.000%     9000       90     60  too few comments to tell")

	// Whether each is read, what the switch would add, and what is read.
	r.PerComment = 0.001
	days := func(place int, state string, named int64) store.NameLine {
		return store.NameLine{Place: place, State: state, Daily: store.NameTotals{Comments: 20_000, Named: named, Extra: named}}
	}
	lines := r.Lines
	r.Lines = []store.NameLine{days(0, store.NameOver, 9_000), days(1, store.NamePassed, 300), days(2, store.NameTrial, 20),
		days(3, store.NameReleased, 8_000), days(4, store.NameHeld, 10)}
	r.Reading = store.NameReading{Extra: 8_320, OneOff: 12_000}
	out = print(r, 50, nil)
	has(out, "0  45.000%    20000     9000   9000  held back, over 1%", "300    300  passed, over 1%", "20     20  on trial",
		"8000   8000  released by a person, over 1%", "10     10  held back by a person",
		"without the 2 names held back: about 4160 extra a day, $ 4.16",
		"is off (analysis.tracked_names.apply); the switch would also read about 12000 comments held unread over the last 30 days, once: $ 12.00")
	daily, r.Reading = 20_000, store.NameReading{New: 700, Held: 500, Waiting: 9_000, Searching: true}
	has(print(r, 50, nil), "is on: today 700 comments as they came and 500 from those held, of at most 20000; 9000 held ones wait ($ 9.00), and the search for more goes on")
	daily, r.Lines, r.Reading = 0, lines, store.NameReading{}

	r.PerComment, r.CostDays = 0.0001, 0
	has(print(r, 50, nil), "a comment is taken to cost $0.000100 (--price): none was measured", "a day      4500           45  1.00%     30  0.00")
	r.CostDays = 7

	// Over texts given: only what the sample would read is known.
	r.PerComment = 0.0002
	r.Set.Checked = store.NameTotals{Comments: 20_000, Named: 400}
	r.Days, r.Total = 0, store.NameTotals{}
	r.Lines = []store.NameLine{{Place: 0, Checked: store.NameTotals{Comments: 20_000, Named: 400}}}
	has(print(r, 50, &countedTexts{of: "the texts given", row: "the texts given", share: 0.10}), "counted over the texts given; extra: those outside our own sample, which reads 10% of all comments",
		"the texts given     20000          400  2.00%    360  0.07", "over 1%")
}
