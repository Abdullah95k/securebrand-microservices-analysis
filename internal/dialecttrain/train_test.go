package dialecttrain

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

// fake is a Source over labels and texts held in memory.
type fake struct {
	labels []Label
	texts  map[Pass][]Text
	est    uint64 // per read
	reads  []Pass
	asked  map[Pass][]string
	limits []uint64
}

func (f *fake) Check(context.Context, []string) error { return nil }
func (f *fake) EstimateLabels(context.Context, Window) (uint64, error) {
	return f.est, nil
}
func (f *fake) Labels(_ context.Context, _ Window, _ []string, limit uint64, fn func(Label)) (uint64, error) {
	f.limits = append(f.limits, limit)
	for _, l := range f.labels {
		fn(l)
	}
	return f.est, nil
}
func (f *fake) EstimateTexts(context.Context, Pass) (uint64, error) { return f.est, nil }
func (f *fake) Texts(_ context.Context, p Pass, ids []string, limit uint64, fn func(Text)) (uint64, error) {
	f.reads = append(f.reads, p)
	f.asked[p] = ids
	f.limits = append(f.limits, limit)
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	for _, t := range f.texts[p] {
		if want[t.ID] {
			fn(t)
		}
	}
	return f.est, nil
}

var words = map[string][]string{
	"iraqi":    {"شلون", "شكو", "ماكو", "هسه", "زين", "كلش", "اكو", "عيوني"},
	"egyptian": {"ازيك", "عايز", "كده", "اوي", "ده", "دي", "ازاي", "حلوه"},
}

func phrase(rng *rand.Rand, d string) string {
	ws := words[d]
	out := make([]string, 4)
	for i := range out {
		out[i] = ws[rng.IntN(len(ws))]
	}
	return strings.Join(out, " ")
}

func month(y int, m time.Month) time.Time { return time.Date(y, m, 1, 0, 0, 0, 0, time.UTC) }

func TestTrain(t *testing.T) {
	dec, nov, oct := month(2026, time.December), month(2026, time.November), month(2026, time.October)
	f := &fake{texts: map[Pass][]Text{}, asked: map[Pass][]string{}, est: 10}
	rng := rand.New(rand.NewPCG(5, 6))
	add := func(platform, id, d string, m time.Time, cv int64, texts map[time.Time][]Text) {
		f.labels = append(f.labels, Label{Platform: platform, ID: id, Kind: "comment", Dialect: d, ContentVersion: cv, Month: m})
		for tm, ts := range texts {
			p := Pass{Kind: "comment", Platform: platform, Month: tm}
			f.texts[p] = append(f.texts[p], ts...)
		}
	}
	// Enough items of two dialects to train on, all found in their month.
	for i := 0; i < 400; i++ {
		d := "iraqi"
		if i%2 == 1 {
			d = "egyptian"
		}
		id := fmt.Sprintf("fb:comment:%d", i)
		add("fb", id, d, dec, 1, map[time.Time][]Text{dec: {{ID: id, Version: 1, Text: phrase(rng, d)}}})
	}
	// The version the AI read wins over a later one.
	add("fb", "fb:comment:v", "iraqi", dec, 1, map[time.Time][]Text{dec: {
		{ID: "fb:comment:v", Version: 2, Text: "later edit"}, {ID: "fb:comment:v", Version: 1, Text: "شلون شكو ماكو اليوم"},
		{ID: "fb:comment:v", Version: 3, Text: "another"}}})
	// Analysed in December, observed in November: found on the second read.
	add("fb", "fb:comment:b", "egyptian", dec, 1, map[time.Time][]Text{nov: {{ID: "fb:comment:b", Version: 1, Text: "ازيك عايز كده اوي"}}})
	// Analysed in November, text in October (before the window): not found.
	add("fb", "fb:comment:d", "iraqi", nov, 1, map[time.Time][]Text{oct: {{ID: "fb:comment:d", Version: 1, Text: "شلون"}}})
	// "other" is Arabic of another dialect; another platform.
	add("ig", "ig:comment:e", "other", dec, 1, map[time.Time][]Text{dec: {{ID: "ig:comment:e", Version: 1, Text: "واش راك لاباس"}}})

	b := &Budget{Total: 1000}
	res, err := Train(context.Background(), f, Options{Window: Window{From: nov.AddDate(0, 0, 3), Until: month(2027, time.January)},
		Kinds: []string{"comment"}, MaxN: 4, MinDF: 2, Bits: 16}, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Reads: fb December, fb November (its own item and December's one not
	// found), ig December; ig November had nothing to ask for.
	want := []Pass{{"comment", "fb", dec}, {"comment", "fb", nov}, {"comment", "ig", dec}}
	if fmt.Sprint(f.reads) != fmt.Sprint(want) {
		t.Fatalf("reads %v, want %v", f.reads, want)
	}
	if got := f.asked[want[1]]; fmt.Sprint(got) != "[fb:comment:b fb:comment:d]" {
		t.Fatalf("November asked %v", got)
	}
	if res.NotFound != 1 || res.Passes != 3 || res.Labels["other"] != 1 || res.Labels["iraqi"] != 202 {
		t.Fatalf("result %+v", res)
	}
	train := 0
	for _, n := range res.Counts.Train {
		train += n
	}
	if train+res.Counts.Calibrate+res.Counts.Test+res.Counts.Duplicates+res.Counts.NoLetters != 403 {
		t.Fatalf("counts %+v", res.Counts)
	}
	if res.Counts.NoLetters != 0 {
		t.Fatalf("the version the AI read wasn't taken: %+v", res.Counts)
	}
	// Labels (10), then 3 reads of 10, out of 4 planned reads.
	if res.RowsRead != 40 || f.limits[0] != 1000 || f.limits[1] != 990 || f.limits[2] != 980 {
		t.Fatalf("rows read %d, limits %v", res.RowsRead, f.limits)
	}
	if res.Model == nil || res.Eval.Items != res.Counts.Test {
		t.Fatalf("model %v, evaluation %+v", res.Model, res.Eval)
	}

	// A run whose reads would go over its cap stops before reading texts:
	// labels 10, 4 reads of 10, and each of the 404 items' ID sent at most
	// twice.
	f2 := &fake{labels: f.labels, texts: f.texts, asked: map[Pass][]string{}, est: 10}
	_, err = Train(context.Background(), f2, Options{Window: Window{From: nov, Until: month(2027, time.January)},
		Kinds: []string{"comment"}, MaxN: 4, MinDF: 2, Bits: 16}, &Budget{Total: 857}, nil)
	var need *NeedRowsError
	if !errors.As(err, &need) || need.Need != 858 || len(f2.reads) != 0 {
		t.Fatalf("err %v, reads %v", err, f2.reads)
	}
}

func TestBudgetPacing(t *testing.T) {
	now := time.Date(2026, 12, 21, 3, 0, 0, 0, time.UTC)
	var slept []time.Duration
	b := &Budget{PerHour: 100, Now: func() time.Time { return now },
		Sleep: func(_ context.Context, d time.Duration) error { slept = append(slept, d); now = now.Add(d); return nil }}
	if l, err := b.Reserve(context.Background(), 60); err != nil || l != 100 {
		t.Fatalf("limit %d, %v", l, err)
	}
	b.Spend(60)
	now = now.Add(10 * time.Minute)
	if l, err := b.Reserve(context.Background(), 30); err != nil || l != 40 {
		t.Fatalf("limit %d, %v", l, err)
	}
	b.Spend(30)
	// 90 read in the last hour: a read of 50 waits for the first read to
	// be an hour old.
	if l, err := b.Reserve(context.Background(), 50); err != nil || l != 70 {
		t.Fatalf("limit %d, %v", l, err)
	}
	if len(slept) != 1 || slept[0] != 50*time.Minute+time.Second {
		t.Fatalf("slept %v", slept)
	}
	var need *NeedRowsError
	if _, err := b.Reserve(context.Background(), 101); !errors.As(err, &need) || !need.PerHour {
		t.Fatalf("a read over the hourly figure: %v", err)
	}
	// A cancelled wait ends the run.
	b.Spend(100)
	b.Sleep = nil
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := b.Reserve(ctx, 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
	if (&Budget{}).Total != 0 {
		t.Fatal()
	}
	if l, err := (&Budget{}).Reserve(context.Background(), 1e9); err != nil || l != 0 {
		t.Fatalf("no budget: %d, %v", l, err)
	}
}

func TestMonths(t *testing.T) {
	got := months(Window{From: time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC), Until: month(2027, time.January)})
	if fmt.Sprint(got) != fmt.Sprint([]time.Time{month(2026, 12), month(2026, 11), month(2026, 10)}) {
		t.Fatalf("months %v", got)
	}
}
