package main

import (
	"reflect"
	"strings"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

func TestReadPeople(t *testing.T) {
	got, err := readPeople("# five each\n12 13,14\r\n\n  15\t16 # small ones\n")
	if err != nil || !reflect.DeepEqual(got, [][]int64{{12, 13, 14}, {15, 16}}) {
		t.Fatalf("%v (%v)", got, err)
	}
	for in, want := range map[string]string{"12 13\nsomebody 14": "line 2", "12\n0": "line 2", "71 72\n\n73 72": "line 3"} {
		_, err := readPeople(in)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %s named", in, err, want)
		} else if strings.Contains(err.Error(), "somebody") || strings.Contains(err.Error(), "72") {
			t.Errorf("%q: the error repeats the list: %v", in, err)
		}
	}
}

// TestCompareReport: what can't be measured is said, not shown as 0.
func TestCompareReport(t *testing.T) {
	r := store.FaceComparison{Sample: "1", Chosen: 5, Unreadable: 5}
	if out := compareReport(store.FaceSample{}, r); !strings.Contains(out, "5 faces chosen, 5 without a crop, 0 compared") || strings.Contains(out, "MODEL") {
		t.Fatal(out)
	}
	r.Faces = 900
	r.Accounts.SetOn, r.Accounts.CheckedOn = 100_000, 100_000
	today := store.FaceModelResult{Model: "today", Dims: 128, Millis: 9.5, AsLive: 0.998}
	today.ByAccounts[0] = store.FaceModelLine{Enough: true, Line: 0.512, Checked: 0.0011}
	today.Groups = store.FaceModelGroups{Join: 0.62, JoinOne: 0.7, JoinMean: 0.45, Groups: 700, Shared: 50, InShared: 250, Largest: 9, SamePicture: 2}
	other := store.FaceModelResult{Model: "other", Dims: 512, Millis: 200}
	other.ByAccounts[0] = store.FaceModelLine{Enough: true, Line: 0.3, Checked: 0.0009}
	r.Models = []store.FaceModelResult{today, other}
	fields := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	out := fields(compareReport(store.FaceSample{}, r))
	for _, want := range []string{
		"today 128 9.5 0.998", "other 512 200.0 - ",
		"1 in 1000 today 0.512 0.1100% - - - - - - -", "1 in 10000 too few pairs", "1 in 100000 too few pairs",
		"today 0.620 / 0.700 / 0.450 700 50 250 9 2 - - -",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	// With people, and one size without a pair.
	r.People, r.SamePerson, r.BySide, r.Pictures.SetOn = 6, 90, [3]int{60, 30, 0}, 10
	l := &r.Models[0].ByAccounts[0]
	l.Found, l.Low, l.High, l.Ranged, l.BySide, l.InPicture = 0.5, 0.4, 0.6, true, [3]float64{0.3, 0.7}, 0.1
	l = &r.Models[1].ByAccounts[0]
	l.Found, l.Low, l.High, l.Ranged, l.More, l.MoreLow, l.MoreHigh = 0.8, 0.7, 0.9, true, 0.3, 0.2, 0.4
	r.Models[1].Groups = store.FaceModelGroups{Spread: 1.5, UpToThree: 6, Mixed: 1}
	out = fields(compareReport(store.FaceSample{People: 6, NotFound: 2}, r))
	for _, want := range []string{
		"6 with pairs, 90 pairs of one person (smaller face under 80 px: 60; 80 to 160: 30; larger: 0). 2 face numbers of the list not found.",
		"today 0.512 0.1100% 50.0 40.0 to 60.0 - 30.0 70.0 - 10.00%", "80.0 70.0 to 90.0 +30.0 (+20.0 to +40.0) 0.0 0.0 - 0.00%", "1.5 6 of 6 1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}
