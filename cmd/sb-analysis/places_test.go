package main

import (
	"bytes"
	"context"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/location"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/places"
)

type accounts []*contentv1.Account

func (as accounts) Accounts(_ context.Context, platform, _ string, _ int, _ uint64, _ *atomic.Uint64, each func(*contentv1.Account) error) (archive.AccountPage, error) {
	var p archive.AccountPage
	for _, a := range as {
		if a.GetEnvelope().GetPlatform() == platform {
			p.Accounts++
			if err := each(a); err != nil {
				return p, err
			}
		}
	}
	return p, nil
}

// TestPlacesSheet: the page shows what an account writes and the place we give
// it, safely; the counts beside it name nobody. SB_PLACES_PAGE writes it to a
// file, to look at.
func TestPlacesSheet(t *testing.T) {
	lists, err := location.Default()
	if err != nil {
		t.Fatal(err)
	}
	of := func(platform, id, handle, name, bio string) *contentv1.Account {
		return &contentv1.Account{Envelope: &contentv1.Envelope{Id: platform + ":account:" + id, Platform: platform}, Handle: handle, DisplayName: name,
			Url: "https://example.com/" + id, Bio: &contentv1.Text{Text: bio}}
	}
	shop := of("fb", "1", "karada.sweets", "حلويات الاختبار", "اطيب الحلويات\nالتوصيل لكل بغداد 🇮🇶")
	shop.Contact = &contentv1.Contact{Phones: []string{"0770 000 0000"}, Addresses: []string{"بغداد، الكرادة، شارع 62"}}
	shop.Links = []*contentv1.Link{{Url: "https://shop.example.iq", Domain: "example.iq"}}
	shop.Location = &contentv1.Location{Name: "Baghdad", CountryCode: "IQ"}
	bad := of("yt", "4", "basra.test", `<script>alert(1)</script>`, `"><img src=x onerror=alert(1)>`)
	bad.Url = "javascript:alert(1)"
	as := accounts{shop, of("ig", "2", "mosul_test_cars", "سيارات الاختبار", "بيع وشراء السيارات"), of("tt", "3", "someone", "شخص", "من اربيل"), bad,
		of("tt", "5", "nobody", "لا احد", "اهلا وسهلا")}
	for range 5 {
		a := of("yt", "6", "channel", "قناة", "اهلا")
		a.StatedCountry = "Somewhere"
		as = append(as, a)
	}
	odd := of("yt", "7", "channel7", "قناة", "اهلا")
	odd.StatedCountry = "nobody's own word"
	as = append(as, odd)
	var page, log bytes.Buffer
	if err := placesSheet(context.Background(), as, lists, places.NewSample(lists, 1, 200), 200, 8, nil, 1_000_000, &page, &log); err != nil {
		t.Fatal(err)
	}
	if f := os.Getenv("SB_PLACES_PAGE"); f != "" {
		if err := os.WriteFile(f, page.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	html := page.String()
	for _, want := range []string{"حلويات الاختبار", "Baghdad governorate, Iraq", "@mosul_test_cars", "Mosul, Nineveh governorate, Iraq", "A place in the handle", "0770 000 0000",
		`data-found="location=1 bio=1 handle=2"`, `href="https://example.com/2"`, "&lt;script&gt;alert(1)&lt;/script&gt;"} {
		if !strings.Contains(html, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	for _, never := range []string{"<script>alert", "<img src=x", `href="#`, "لا احد"} {
		if strings.Contains(html, never) {
			t.Errorf("the page has %q", never)
		}
	}
	if n := strings.Count(html, `data-kind="a"`); n != 4 {
		t.Errorf("%d cards", n)
	}
	for _, never := range []string{"karada", "mosul", "Mosul", "اختبار", "0770", "example"} {
		if strings.Contains(log.String(), never) {
			t.Errorf("the counts name %q:\n%s", never, log.String())
		}
	}
	if !strings.Contains(log.String(), "11 accounts with a whole record, 4 of them with a place") ||
		!strings.Contains(log.String(), "6 accounts have a country from their platform; our list doesn't know 6 of them: \"Somewhere\" 5.\n") {
		t.Error(log.String())
	}
	// Only some signs.
	page.Reset()
	only, err := placesSigns("handle, bio,handle")
	if err != nil || len(only) != 2 {
		t.Fatal(only, err)
	}
	if err := placesSheet(context.Background(), as, lists, places.NewSample(lists, 1, 200), 200, 8, only, 1_000_000, &page, &log); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(page.String(), `data-kind="a"`); n != 3 || strings.Contains(page.String(), "حلويات الاختبار") {
		t.Errorf("%d cards by two signs", n)
	}
	if _, err := placesSigns("handle,other"); err == nil {
		t.Error("an unknown sign passes")
	}
	if err := placesSheet(context.Background(), accounts{}, lists, places.NewSample(lists, 1, 200), 200, 8, nil, 1_000_000, &page, &log); err == nil {
		t.Error("a page of nobody")
	}
}

func TestPlacesScore(t *testing.T) {
	var b bytes.Buffer
	if err := placesScore(&b, "places-1 bio=3000:38+2+0 flag=1000:10+10+1 handle=900:19+0+1 krd=100:1+1+0 landline=5:0+0+3"); err != nil {
		t.Fatal(err)
	}
	got := b.String()
	for _, want := range []string{
		"  bio              3000     38      2           0    95 (83 to 99)\n",
		"  flag             1000     10     10           1    50 (30 to 70)  below\n",
		"  handle            900     19      0           1   100 (83 to 100)\n",
		"  landline            5      0      0           3   nothing to say\n",
		"Together, each sign by its number of accounts: 84 of 100.\n", // (0.95 x 3000 + 0.5 x 1000) / 4000
		"Together, each sign by its number of accounts: 95 of 100.\n", // (900 + 50) / 1000
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q:\n%s", want, got)
		}
	}
	for _, bad := range []string{"", "places-1", "logos bio=1:1+0+0", "places-1 bio", "places-1 bio=5:1+1", "places-1 bio=5:1+1+x", "places-1 bio=5:-1+1+1",
		"places-1 other=5:1+1+1", "places-1 bio=5:1+1+1 bio=5:1+1+1", "places-1 bio=2:1+1+1"} {
		if err := placesScore(&b, bad); err == nil {
			t.Errorf("%q passes", bad)
		}
	}
	if err := placesCmd([]string{"other"}); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Errorf("%v", err)
	}
	if err := placesCmd([]string{"sheet", "--cards", "1"}); err == nil {
		t.Error("a page with one card")
	}
}
