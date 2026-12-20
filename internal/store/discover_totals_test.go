package store

import (
	"context"
	"testing"
	"time"
)

// TestTermTotals: each counted day adds its terms to the running totals
// (D-095: 5 items in all, no window), a term seen once a day included; the
// window reads a term by its totals on the last day it was seen; migration
// 00021 rebuilds the totals from the days kept before it.
func TestTermTotals(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	day := func(i int) time.Time { return time.Date(2026, 12, 10+i, 0, 0, 0, 0, time.UTC) }
	once := DiscoveryTerm{Group: "g", Kind: "hashtag", Term: "#once", Items: 1, Authors: 1, Sources: 1, Spelling: "#Once"}
	kept := DiscoveryTerm{Group: "g", Kind: "phrase", Term: "two words", Items: 2, Authors: 2, Sources: 1, Spelling: "two words"}
	for i := 0; i < 5; i++ {
		d := DiscoveryDay{Day: day(i), Items: 100, Matched: 10, Groups: map[string]int{"g": 10},
			Terms: []DiscoveryTerm{kept}, Background: map[string]int{kept.Term: 4},
			Totals: []DiscoveryTotal{{DiscoveryTerm: once, Background: 1}, {DiscoveryTerm: kept, Background: 4}}}
		if i == 4 {
			d.Totals = d.Totals[:1] // "two words" not seen on the last day
			d.Terms, d.Background = nil, nil
		}
		if ok, err := s.WriteDiscoveryDay(ctx, d); err != nil || !ok {
			t.Fatalf("day %d: %v %v", i, ok, err)
		}
	}
	// A day already there adds nothing.
	if ok, err := s.WriteDiscoveryDay(ctx, DiscoveryDay{Day: day(4), Groups: map[string]int{"g": 1},
		Totals: []DiscoveryTotal{{DiscoveryTerm: once}}}); err != nil || ok {
		t.Fatalf("day written twice: %v %v", ok, err)
	}
	total := func(term string) (items, days int, gi, bg, all int64, first, last time.Time) {
		t.Helper()
		if err := s.DB.QueryRow(ctx, `SELECT items, days, group_items, background, all_items, first_day, last_day
			FROM analysis.keyword_term_totals WHERE grp = 'g' AND term = $1`, term).Scan(&items, &days, &gi, &bg, &all, &first, &last); err != nil {
			t.Fatalf("%s: %v", term, err)
		}
		return
	}
	if items, days, gi, bg, all, first, last := total("#once"); items != 5 || days != 5 || gi != 50 || bg != 5 || all != 500 ||
		!first.Equal(day(0)) || !last.Equal(day(4)) {
		t.Fatalf("#once: %d items, %d days, %d/%d/%d, %v..%v", items, days, gi, bg, all, first, last)
	}
	if items, days, _, _, _, _, last := total("two words"); items != 8 || days != 4 || !last.Equal(day(3)) {
		t.Fatalf("two words: %d items, %d days, last %v", items, days, last)
	}

	ws, before, err := s.DiscoveryWindow(ctx, day(4), 5)
	if err != nil || before != 4 {
		t.Fatalf("window: %v, %d days before", err, before)
	}
	// Before reads the kept daily rows (2 items a day or more): 0 here.
	if len(ws) != 1 || ws[0].Term != "#once" || ws[0].Items != 5 || ws[0].Today != 1 || ws[0].Before != 0 ||
		ws[0].Spelling != "#Once" || ws[0].GroupItems != 50 || ws[0].AllItems != 500 {
		t.Fatalf("window on the last day: %+v", ws)
	}
	if ws, _, err := s.DiscoveryWindow(ctx, day(3), 5); err != nil || len(ws) != 1 || ws[0].Term != "two words" || ws[0].Items != 8 ||
		ws[0].Today != 2 || ws[0].Before != 6 {
		t.Fatalf("window on a day seen: %+v (%v)", ws, err)
	}

	// The migration rebuilds the totals from the kept daily rows: terms
	// seen once a day before it were not kept. Down to 00020, then up.
	var version int
	for {
		if err := s.DB.QueryRow(ctx, `SELECT max(version_id) FROM `+VersionTable+` WHERE is_applied`).Scan(&version); err != nil {
			t.Fatal(err)
		}
		if version <= 20 {
			break
		}
		if err := MigrateDown(ctx, s.DB); err != nil {
			t.Fatal(err)
		}
	}
	if err := Migrate(ctx, s.DB); err != nil {
		t.Fatal(err)
	}
	if items, days, gi, bg, all, first, last := total("two words"); items != 8 || days != 4 || gi != 40 || bg != 16 || all != 400 ||
		!first.Equal(day(0)) || !last.Equal(day(3)) {
		t.Fatalf("backfilled: %d items, %d days, %d/%d/%d, %v..%v", items, days, gi, bg, all, first, last)
	}
	var n, last int
	if err := s.DB.QueryRow(ctx, `SELECT count(*), max(last_items) FROM analysis.keyword_term_totals`).Scan(&n, &last); err != nil ||
		n != 1 || last != 2 {
		t.Fatalf("backfilled %d terms, %d items on the last day (%v)", n, last, err)
	}
}
