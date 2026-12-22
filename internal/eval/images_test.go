package eval

import (
	"bytes"
	"math"
	"strings"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

func TestCompareImages(t *testing.T) {
	ref := core.MediaResult{Sentiment: "negative", PeopleCount: 2, TextInImage: "الشبكة مقطوعة في البصرة", AdType: "paid",
		Logos: []core.Logo{{ID: "zain", Name: "Zain"}}, Topics: []string{"network", "price"},
		Entities: []core.Entity{{ID: "zain", Name: "Zain", Type: "company"}, {Name: "Basra", Type: "place"}}}
	other := core.MediaResult{Sentiment: "negative", PeopleCount: 1, TextInImage: "البصرة الشبكه في في", Legal: []string{"gambling"},
		Logos: []core.Logo{{ID: "zain", Name: "زين"}, {Name: "Other"}}, Topics: []string{"network"},
		Entities: []core.Entity{{Name: "basra", Type: "place"}}}
	plain, wrong := core.MediaResult{Sentiment: "neutral"}, core.MediaResult{Sentiment: "positive", PeopleCount: 1}
	pairs := []ImagePair{
		{Kind: "content", Outcome: "ok", LatencyMS: 3000, Reference: &ref, Other: &other},
		{Kind: "thumbnail", Outcome: "ok", LatencyMS: 1000, Reference: &plain, Other: &wrong},
		{Kind: "thumbnail", Outcome: "timeout", LatencyMS: 9000, Reference: &plain},
	}
	a := CompareImages(pairs)
	if a.Images != 3 || a.Answered != 2 || a.Outcomes["timeout"] != 1 || a.Sentiment != 0.5 || a.People != 0.5 || a.Text != 1 || a.TextBoth != 1 {
		t.Fatalf("%+v", a)
	}
	for name, c := range map[string]struct {
		got        PRF
		tp, fp, fn int
	}{
		"words":    {a.Words, 3, 1, 1}, // the word read twice counts once too often
		"logos":    {a.Logos, 1, 1, 0},
		"entities": {a.Entities, 1, 0, 1},
		"topics":   {a.Topics, 1, 0, 1},
		"ad":       {a.Rare["ad: paid"], 0, 0, 1},
		"legal":    {a.Rare["legal: gambling"], 0, 1, 0},
	} {
		if c.got.TP != c.tp || c.got.FP != c.fp || c.got.FN != c.fn {
			t.Errorf("%s: %+v", name, c.got)
		}
	}
	if a.LatencyMS != [2]int64{3000, 3000} || math.IsNaN(a.SentimentF1) {
		t.Errorf("latency %v, F1 %v", a.LatencyMS, a.SentimentF1)
	}

	var b bytes.Buffer
	if err := WriteImageReport(&b, "own", "today", pairs); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{"Agreement with today can't show that a model is better than today, or where today is wrong.",
		"3 images, 2 answered. timeout: 1.", "| Logos | 1 | 1 (100.0%) | 1 |", "| ad: paid | 1 | 0 | 0 |", "| thumbnail | 2 | 1 |"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	// Counts and scores only.
	for _, never := range []string{"البصرة", "Zain", "zain", "Basra", "basra"} {
		if strings.Contains(out, never) {
			t.Errorf("the report shows %q", never)
		}
	}
	b.Reset()
	if err := WriteImageReport(&b, "own", "today", pairs[2:]); err != nil || !strings.Contains(b.String(), "1 images, 0 answered") {
		t.Fatalf("%v\n%s", err, b.String())
	}
}
