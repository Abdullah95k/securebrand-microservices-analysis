package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	contracts "github.com/abdullah95k/securebrand-contracts"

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

// TestPrintEveryday: the days compared, then the words by kind and band, in
// counts only; nothing compared yet says so.
func TestPrintEveryday(t *testing.T) {
	var b bytes.Buffer
	day := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	if err := printEveryday(&b, []store.Comparison{{Day: day, HomeAccounts: 900, AwayAccounts: 80, HomePosts: 50000, AwayPosts: 7000,
		Terms: 400, EverydayTerms: 30, Variants: 200, EverydayVariants: 4, ComparedAt: day.Add(28 * time.Hour), Seconds: 12}},
		[]store.ComparedCount{{Kind: "1 terms, active", Words: 400, Compared: 390, TooFew: 300, Everyday: 30, Out: 29, Bands: [6]int{5, 10, 15, 20, 25, 15}}},
		time.UTC); err != nil {
		t.Fatal(err)
	}
	want := "2027-01-02  tied to Iraq: accounts 900, posts 50000; from abroad: accounts 80, posts 7000; terms 400, everyday 30; variants 200, everyday 4  (2027-01-03 04:00 in 12s)\n" +
		"times as frequent at accounts tied to Iraq as at those from abroad (few: seen too seldom abroad to judge):\n" +
		"1 terms, active: 400, compared 390: few 300, under 1 5, 1-2 10, 2-3 15, 3-5 20, 5-10 25, 10+ 15; everyday 30, sent as such 29\n"
	if b.String() != want {
		t.Fatalf("got\n%s\nwant\n%s", b.String(), want)
	}
	b.Reset()
	if err := printEveryday(&b, nil, nil, time.UTC); err != nil || !strings.Contains(b.String(), "nothing compared yet") {
		t.Fatalf("empty: %q (%v)", b.String(), err)
	}
}

// TestOverride: a hashtag keeps its # in its key, a phrase is normalised;
// a pin needs a group and a language of the closed list (Arabizi told
// apart by the script), and gets a keyword ID; a block needs a language
// and may have no group;
// unpin and unblock lift the pin or the block; the message names no term.
func TestOverride(t *testing.T) {
	o, err := override("pin", " #زين_كاش ", "zain-iraq", "ar", "", "")
	if err != nil || o.Term != "#زين_كاش" || o.Kind != "hashtag" || o.Action != "pin" || o.By != "cli" || o.Script != "arabic" ||
		o.KeywordID != contracts.KeywordID("zain-iraq", "ar", "#زين_كاش") {
		t.Fatalf("pin %+v (%v)", o, err)
	}
	if o, err := override("pin", "zain cash", "zain-iraq", "ar", "me", ""); err != nil || o.Language != "ar-Latn" || o.Term != "zain cash" {
		t.Fatalf("Arabizi pin %+v (%v)", o, err)
	}
	if o, err := override("block", "باقة", "", "ckb", "me", ""); err != nil || o.Language != "ckb" || o.KeywordID != "" {
		t.Fatalf("block %+v (%v)", o, err)
	}
	for _, bad := range [][3]string{{"pin", "x y", ""}, {"pin", "باقة", "zain-iraq"}, {"block", "", ""}, {"unpin", "باقة", ""},
		{"block", "باقة", "Zain Iraq"}, {"block", "باقة", ""}} {
		lang := ""
		if bad[1] == "x y" || bad[2] == "Zain Iraq" {
			lang = "ar"
		}
		if _, err := override(bad[0], bad[1], bad[2], lang, "me", ""); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
	if o, err := override("unblock", "باقة", "", "", "me", ""); err != nil || o.Action != "block" || o.Term != "باقه" || o.Group != "" {
		t.Fatalf("unblock %+v (%v)", o, err)
	}
	var b strings.Builder
	if err := printOverride(&b, "block", "", true, true, store.Settled{Deactivated: 1, Blocked: 1}); err != nil {
		t.Fatal(err)
	}
	if got := b.String(); !strings.Contains(got, "every group") || !strings.Contains(got, "pin it had was lifted") || !strings.Contains(got, "1 blocked") {
		t.Fatalf("message %q", got)
	}
	b.Reset()
	_ = printOverride(&b, "unpin", "zain-iraq", false, false, store.Settled{Skipped: true})
	if got := b.String(); !strings.Contains(got, "no such override") || !strings.Contains(got, "next pass") {
		t.Fatalf("message %q", got)
	}
}
