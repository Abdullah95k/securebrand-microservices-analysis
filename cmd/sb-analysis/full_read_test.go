package main

import (
	"strings"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// TestReadFullKeys: one entry a line, doubles once; a wrong line stops all and
// is named by its number, never by what it holds; an empty list is refused.
func TestReadFullKeys(t *testing.T) {
	keys, err := readFullKeys(strings.NewReader("account fb:account:1\n\npost tt:post:7\n account   fb:account:1 \n"))
	if err != nil || len(keys) != 2 || keys[0] != (store.FullKey{Kind: "account", Key: "fb:account:1"}) || keys[1] != (store.FullKey{Kind: "post", Key: "tt:post:7"}) {
		t.Fatalf("%+v (%v)", keys, err)
	}
	for in, want := range map[string]string{
		"post tt:post:7\nsecret":                      "line 2",
		"page fb:account:secret":                      "line 1",
		"post secret":                                 "line 1",
		"post zz:post:secret":                         "line 1",
		"post fb:":                                    "line 1",
		"post fb:post:secret 5":                       "line 1",
		"post fb:post:secret\naccount fb:post:secret": "line 2",
		"\n \n": "empty",
	} {
		keys, err := readFullKeys(strings.NewReader(in))
		if err == nil || keys != nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "secret") {
			t.Errorf("%q: %v (%v), want %q", in, keys, err, want)
		}
	}
}

// TestPrintFullCount: a line a platform and one for all, with what is paid
// once and what a day.
func TestPrintFullCount(t *testing.T) {
	var b strings.Builder
	by := map[string]*store.FullCount{
		"tiktok":   {Read: 10, Queued: 1, Aside: 900, Behind: 100, Posts: 50, Requests: 100, OldPosts: 100, Day: 100, DayRequests: 10},
		"facebook": {Aside: 1000, Posts: 10, Requests: 100},
	}
	if err := printFullCount(&b, by, 30, 7, 2, fullPrice{Request: 0.001, Comment: 0.0001, Post: 0.0005}); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, l := range strings.Split(b.String(), "\n") {
		got = append(got, strings.Join(strings.Fields(l), " "))
	}
	out := strings.Join(got, "\n")
	for _, want := range []string{"last 30 days, under 7 accounts (2 posts of the set aren't here yet)", "\nfacebook 0 0 1000 0 10 100 0 0.20 0 0 0.00\ntiktok 10 1 900 100 50 100 100 0.25 100 10 0.02\nall 10 1 1900 100 60 200 100 0.45 100 10 0.02\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
}

// TestPrintGone: what ClickHouse has more than this database, never less than
// none, and its cost with a request for each post.
func TestPrintGone(t *testing.T) {
	var b strings.Builder
	there := map[string]archive.SetCount{"tiktok": {Comments: 1500, Posts: 20}, "facebook": {Comments: 900, Posts: 9}, "youtube": {Comments: 3, Posts: 7}}
	here := map[string]*store.FullCount{"tiktok": {Read: 300, Queued: 50, Aside: 100, Behind: 50, OldPosts: 9}, "facebook": {Aside: 1000}}
	if err := printGone(&b, there, here, 40, fullPrice{Request: 0.001, Comment: 0.0001, Post: 9}); err != nil {
		t.Fatal(err)
	}
	want := "facebook: 900 there, 1000 here: 0 to fetch, $0.00 at most\ntiktok: 1500 there, 500 here: 1000 to fetch, $0.12 at most\n" +
		"youtube: 3 there, 0 here: 3 to fetch, $0.00 at most\nall: 1003 to fetch, $0.13 at most\n"
	if !strings.Contains(b.String(), want) {
		t.Fatalf("no %q in\n%s", want, b.String())
	}
}

// TestStatsFullLine: the set's line is in the report while it is on or once it
// has paid.
func TestStatsFullLine(t *testing.T) {
	for want, l := range map[string]store.LineMoney{
		"$3.00 a day, $20.00 in all, $15.00 left; paid $1.00 today, $5.00 in all; 4 old ones wait for it": {DailyUSD: 3, TotalUSD: 20, Spent: 5, Today: 1},
		"off; paid $0.00 today, $5.00 in all; 4 old ones wait for it":                                     {Spent: 5},
		"": {TotalUSD: 20},
	} {
		var b strings.Builder
		printOld(&b, store.PlatformReport{FullLine: l, OldWaiting: map[string]store.OldWaiting{"tiktok": {Full: 4}}})
		if out := b.String(); !strings.Contains(out, want) || want == "" && strings.Contains(out, "read in full") {
			t.Errorf("%+v: %q, want %q", l, out, want)
		}
	}
}
