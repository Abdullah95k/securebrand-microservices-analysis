package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// TestPrintBrands: without --show no name and no entity ID is printed.
func TestPrintBrands(t *testing.T) {
	rows := []store.BrandRow{
		{Ref: "ref-1", State: store.BrandLinked, By: "code", DecidedAt: time.Unix(1_790_000_000, 0), EntityID: "al-reef",
			Brand: store.Brand{Type: "brand", Name: "مطعم الريف", NameEN: "Al Reef", Spellings: []string{"alreef"}}},
		{Ref: "ref-2", State: store.BrandReview, By: "code", DecidedAt: time.Unix(1_790_000_000, 0), Brand: store.Brand{Type: "brand", Name: "زين"},
			Fits: []store.BrandFit{{EntityID: "zain-iraq", Name: "Zain Iraq", Type: "brand", How: "generic name"}}},
	}
	names := []string{"الريف", "Al Reef", "alreef", "al-reef", "زين", "zain-iraq", "Zain"}
	var plain, shown bytes.Buffer
	if err := printBrands(&plain, rows, false, time.UTC); err != nil {
		t.Fatal(err)
	}
	if err := printBrands(&shown, rows, true, time.UTC); err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if strings.Contains(plain.String(), n) {
			t.Errorf("printed without --show: %q", n)
		}
		if !strings.Contains(shown.String(), n) {
			t.Errorf("--show leaves out %q", n)
		}
	}
	for _, ref := range []string{"ref-1", "ref-2"} {
		if !strings.Contains(plain.String(), ref) {
			t.Errorf("%s isn't listed", ref)
		}
	}
}
