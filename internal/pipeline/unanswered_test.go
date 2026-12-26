package pipeline_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
)

// TestBatchUnanswered: when every request of a batch fails for one reason,
// its texts keep their tries, the route sends no further batch for now, and
// after a restart they are read as usual. When only some fail, those lose one.
func TestBatchUnanswered(t *testing.T) {
	e := setup(t, func(c *config.Analysis) { c.Grouping.MaxItems = 1 })
	ctx := context.Background()
	const comments = 12
	items := make([]*core.Item, comments)
	for i := range items {
		items[i] = comment(i+1, "عرض ممتاز من الشركة "+string(rune('ا'+i)))
		items[i].ContentID = fmt.Sprintf("fb:comment:%d", 100+i)
	}
	e.ingest(t, items...)
	round := func() {
		t.Helper()
		if err := e.p.SubmitBatches(ctx); err != nil {
			t.Fatal(err)
		}
		if err := e.p.PollBatches(ctx); err != nil {
			t.Fatal(err)
		}
	}
	gauge := func() float64 {
		return testutil.ToFloat64(ametrics.BatchUnanswered.WithLabelValues(core.RouteComment))
	}
	tooComplex := &provider.Error{Err: errors.New("batch request errored: Schema is too complex for compilation.")}
	e.primary.Fail = func(provider.Request) error { return tooComplex }
	round()
	waiting := `SELECT count(*) FROM analysis.analysis_queue WHERE attempts = 0 AND request_id IS NULL AND lease_until IS NULL
		AND last_error LIKE '%too complex%'`
	if n := e.count(t, waiting); n != comments {
		t.Fatalf("%d wait with every try left, want %d", n, comments)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.provider_requests WHERE status = 'failed'`); n != comments {
		t.Errorf("%d requests closed, want %d", n, comments)
	}
	if gauge() != 1 {
		t.Error("no sign of it in the metric")
	}

	// Due again, but the route pauses.
	due := func() {
		t.Helper()
		if _, err := e.s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET not_before = now()`); err != nil {
			t.Fatal(err)
		}
	}
	due()
	round()
	if n := e.count(t, `SELECT count(*) FROM analysis.provider_batches`); n != 1 {
		t.Errorf("%d batches sent, want 1", n)
	}

	// A restart with a request the provider takes; one text's own fault
	// takes one of its tries.
	p := pipeline.New(e.s, e.p.Providers, e.p.Taxonomy(), e.p.Cfg, nil)
	p.SetEntities(e.p.Entities())
	e.p = p
	failing := 0
	e.primary.Fail = func(provider.Request) error {
		if failing++; failing == 1 {
			return tooComplex
		}
		return nil
	}
	round()
	if n := e.count(t, `SELECT count(*) FROM analysis.analyses`); n != comments-1 {
		t.Errorf("%d read, want %d", n, comments-1)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.analysis_queue WHERE attempts = 1`); n != 1 {
		t.Errorf("%d lost a try, want 1", n)
	}
	if gauge() != 0 {
		t.Error("the metric still says no batch is answered")
	}

	// An answered batch ends the pause.
	send := func(first int) {
		t.Helper()
		more := make([]*core.Item, comments)
		for i := range more {
			more[i] = comment(i+1, "خدمة سيئة جدا هذا اليوم "+string(rune('ا'+i))+fmt.Sprint(first))
			more[i].ContentID = fmt.Sprintf("fb:comment:%d", first+i)
		}
		e.ingest(t, more...)
		if err := e.p.SubmitBatches(ctx); err != nil {
			t.Fatal(err)
		}
	}
	batches := func() int { return e.count(t, `SELECT count(*) FROM analysis.provider_batches`) }
	if _, err := e.s.DB.Exec(ctx, `DELETE FROM analysis.analysis_queue`); err != nil {
		t.Fatal(err)
	}
	send(200) // two batches on their way
	send(300)
	before := batches()
	sent := 0
	e.primary.Fail = func(provider.Request) error {
		if sent++; sent <= comments {
			return tooComplex // the first comes back unanswered
		}
		return nil
	}
	if err := e.p.PollBatches(ctx); err != nil {
		t.Fatal(err)
	}
	send(400)
	if n := batches() - before; n != 1 || gauge() != 0 {
		t.Errorf("%d batches sent after an answered one, metric %v", n, gauge())
	}
}
