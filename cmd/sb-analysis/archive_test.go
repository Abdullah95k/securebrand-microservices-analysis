package main

import (
	"flag"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

func TestArchiveFlags(t *testing.T) {
	run := func(args ...string) error {
		t.Helper()
		fs := flag.NewFlagSet("report", flag.ContinueOnError)
		a := archiveFlags(fs, 100, 5)
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		_, err := a.window()
		return err
	}
	if err := run("--archive", "--from", "2026-11-01", "--until", "2026-12-01"); err != nil {
		t.Error(err)
	}
	for _, bad := range [][]string{{"--archive"}, {"--from", "2026-11-01"}, {"--from", "2026-12-01", "--until", "2026-12-01"},
		{"--from", "1 Nov", "--until", "2026-12-01"}, {"--from", "2026-11-01", "--until", "2026-12-01", "--sample", "0"}} {
		if run(bad...) == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}

func TestPrintTrackedNamesArchive(t *testing.T) {
	at := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	r := store.NamesReport{From: at.AddDate(0, 0, -7), To: at, PerComment: 0.0001, Set: store.NameSetState{EventID: "e7", SentAt: at, Names: 1},
		Lines: []store.NameLine{{Place: 0}}}
	r = r.WithTexts(store.NameCounts{NameTotals: store.NameTotals{Comments: 200_000, Named: 1_000}})
	var b strings.Builder
	// Each comment counted stands for 100 of them, over 20 days: 5 a day.
	if err := printTrackedNames(&b, r, 50, &countedTexts{of: "the archive", row: "the sample", share: 0.1, aDay: 5, days: 20}, 0); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"counted over the archive; extra: those outside our own sample, which reads 10%",
		"the sample    200000         1000  0.50%    900  0.09", "a day, about   1000000         5000  0.50%   4500  0.45",
		"a day: over the 20 days that had comments"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
}
