package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// TestPrintDiscovered: the days counted, then one line per group with its
// terms by state; nothing counted yet says so.
func TestPrintDiscovered(t *testing.T) {
	var b bytes.Buffer
	day := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	if err := printDiscovered(&b, []store.CountedDay{{Day: day, Items: 130, Matched: 30, Groups: 1, Terms: 40, Seconds: 2,
		CountedAt: time.Date(2026, 12, 20, 0, 5, 0, 0, time.UTC)}},
		[]store.DiscoveredCount{{Group: "g1", State: "candidate", N: 6}, {Group: "g1", State: "rejected", N: 2}, {Group: "g2", State: "candidate", N: 1}},
		time.UTC); err != nil {
		t.Fatal(err)
	}
	want := "2026-12-19  items 130, matched 30, groups 1, terms kept 40  (counted 2026-12-20 00:05 in 2s)\ng1: candidate 6 rejected 2\ng2: candidate 1\n"
	if b.String() != want {
		t.Fatalf("got\n%s\nwant\n%s", b.String(), want)
	}
	b.Reset()
	if err := printDiscovered(&b, nil, nil, time.UTC); err != nil || !strings.Contains(b.String(), "no day counted yet") || !strings.Contains(b.String(), "no discovered term yet") {
		t.Fatalf("empty: %q (%v)", b.String(), err)
	}
}
