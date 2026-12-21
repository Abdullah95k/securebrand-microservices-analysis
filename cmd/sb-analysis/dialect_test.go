package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/dialect"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/dialecttrain"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

func TestDialectPrints(t *testing.T) {
	dec := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	p := &dialecttrain.Plan{Labels: 100, Texts: []dialecttrain.PassEstimate{{Pass: dialecttrain.Pass{Kind: "comment", Month: dec}, Rows: 50}},
		Total: 150}
	var b bytes.Buffer
	if err := printDialectPlan(&b, p, 120, 0); err != nil {
		t.Fatal(err)
	}
	if out := b.String(); !strings.Contains(out, "comment texts 2026-12   50") || !strings.Contains(out, "over --max-rows-read 120") {
		t.Fatalf("plan:\n%s", out)
	}
	b.Reset()
	_ = printDialectPlan(&b, p, 0, 100)
	if !strings.Contains(b.String(), "about 2 hour(s)") {
		t.Fatalf("plan:\n%s", b.String())
	}

	r, err := dialect.NewRun(3, 1, 12)
	if err != nil {
		t.Fatal(err)
	}
	for i, txt := range []string{"شلون شكو ماكو", "ازيك عايز كده", "شكو ماكو هسه", "عايز كده اوي"} {
		r.Add(string(rune('a'+i)), txt, []string{dialect.Iraqi, dialect.Egyptian}[i%2])
	}
	m, ev, err := r.Finish()
	if err != nil {
		t.Fatal(err)
	}
	res := &dialecttrain.Result{Model: m, Eval: ev, Counts: r.Counts(), Labels: map[string]int{"iraqi": 2, "egyptian": 2}, RowsRead: 9, Passes: 1}
	b.Reset()
	if err := printDialectResult(&b, res, 3); err != nil {
		t.Fatal(err)
	}
	if out := b.String(); !strings.Contains(out, "model 3 kept") || !strings.Contains(out, "egyptian 2, iraqi 2") ||
		!strings.Contains(out, "agreement with the AI's labels") || !strings.Contains(out, "0.95") {
		t.Fatalf("result:\n%s", out)
	}

	b.Reset()
	_ = printDialectModels(&b, nil)
	if !strings.Contains(b.String(), "no dialect model kept yet") {
		t.Fatal(b.String())
	}
	evj, _ := json.Marshal(dialect.Evaluation{Accuracy: 0.8125, Items: 16})
	b.Reset()
	_ = printDialectModels(&b, []store.DialectModel{{ID: 2, CreatedAt: dec, WindowStart: dec, WindowEnd: dec.AddDate(0, 1, 0), Kinds: []string{"comment"},
		Classes: []string{"iraqi", "gulf"}, Features: 9, Temperature: 20, Evaluation: evj, RowsRead: 77}})
	if out := b.String(); !strings.Contains(out, "2026-12-01 to 2027-01-01") || !strings.Contains(out, "0.812") || !strings.Contains(out, "iraqi,gulf") {
		t.Fatalf("models:\n%s", out)
	}
}
