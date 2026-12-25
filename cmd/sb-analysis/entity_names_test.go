package main

import (
	"strings"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

func TestPrintEntityNames(t *testing.T) {
	rows := []store.UnlinkedNames{
		{Type: "brand", Entries: 8, InText: 6, Latin: 1, Other: 1},
		{Type: "product"},
	}
	var b strings.Builder
	if err := printEntityNames(&b, rows, "the last 7 days", 50000); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"last 7 days: 8\n", "6 (75.0%)", "1 (12.5%)", "product  0      -", "all      8"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	if strings.Contains(b.String(), "--limit") {
		t.Errorf("says the limit was reached:\n%s", b.String())
	}
	b.Reset()
	if err := printEntityNames(&b, rows, "the last 7 days", 8); err != nil || !strings.Contains(b.String(), "the newest only: --limit 8") {
		t.Errorf("%v: doesn't say that the limit was reached:\n%s", err, b.String())
	}
	b.Reset()
	if err := printEntityNames(&b, rows[1:], "the last 7 days", 8); err != nil || !strings.HasPrefix(b.String(), "no names without an entity ID") {
		t.Errorf("%v: nothing to count:\n%s", err, b.String())
	}
}
