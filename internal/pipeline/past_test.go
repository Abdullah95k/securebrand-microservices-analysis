package pipeline_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

func pastReading(e *env, it *core.Item, model string, r core.Result) store.PastReading {
	r.Sentiment = "negative"
	return store.PastReading{ContentID: it.ContentID, InputHash: it.InputHash(), Version: 1, Route: core.RouteComment, Result: r,
		Prov: core.Provenance{Provider: "anthropic", Model: model, PromptVersion: prompt.PromptVersion, SchemaVersion: prompt.SchemaVersion,
			TaxonomyVersion: "t9", Lane: core.LaneBatch, AnalyzedAt: time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)}}
}

// TestPastReadings: a sweep counts what waits, by what the past readings
// hold for it; with apply the items take theirs, on today's lists of
// entities and topics, and the AI is asked for the others alone.
func TestPastReadings(t *testing.T) {
	e := setup(t, func(c *config.Analysis) { c.Past = config.AnalysisPast{Enabled: true, SweepEvery: time.Minute} })
	ctx := context.Background()
	model := e.p.Cfg.Routes[core.RouteComment].Model
	one, two, three := comment(1, "شبكة اسياسيل خايسة"), comment(2, "شكرا الكم"), comment(3, "سؤال عن الباقة")
	e.ingest(t, one, two, three)
	if _, err := e.s.DB.Exec(ctx, `INSERT INTO analysis.topics (topic_id, name_en, status, merged_into, source, ord) VALUES
		('services.today', 'Today', 'active', NULL, 'model', 1), ('other.gone', 'Gone', 'merged', 'services.today', 'model', 1),
		('other.gossip', 'Gossip', 'rejected', NULL, 'model', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.SavePast(ctx, []store.PastReading{
		pastReading(e, one, model, core.Result{Topics: []string{"other.gone", "other.gossip", "november.only", "@nobody", "@asiacell"},
			Entities: []core.Entity{{ID: "nobody", Name: "شركة لا يعرفها أحد", Type: "brand"}, {ID: "", Name: "اسياسيل", Type: "brand"}}}),
		pastReading(e, two, "a-model-of-then", core.Result{}),
	}); err != nil {
		t.Fatal(err)
	}
	waiting := func(want map[string]float64) {
		t.Helper()
		if err := e.p.SweepPast(ctx); err != nil {
			t.Fatal(err)
		}
		for reading, n := range want {
			if got := testutil.ToFloat64(ametrics.PastWaiting.WithLabelValues(core.KindComment, reading)); got != n {
				t.Errorf("%s: %v waiting, want %v", reading, got, n)
			}
		}
	}
	waiting(map[string]float64{"same": 1, "changed": 0, "other": 1, "none": 1})
	if n := e.count(t, `SELECT count(*) FROM analysis.analyses`); n != 0 {
		t.Fatalf("%d taken without apply", n)
	}

	e.p.Cfg.Past.Apply = true
	before := testutil.ToFloat64(ametrics.PastTaken.WithLabelValues(core.KindComment, "taken"))
	waiting(map[string]float64{"same": 0, "changed": 0, "other": 1, "none": 1})
	if n := testutil.ToFloat64(ametrics.PastTaken.WithLabelValues(core.KindComment, "taken")) - before; n != 1 {
		t.Errorf("%v counted as taken, want 1", n)
	}
	var topics []string
	if err := e.s.DB.QueryRow(ctx, `SELECT topics FROM analysis.analyses WHERE content_id = $1 AND taken_from = 'archive' AND is_current`, one.ContentID).
		Scan(&topics); err != nil {
		t.Fatal(err)
	}
	if want := []string{"services.today", "november.only", "@asiacell"}; !slices.Equal(topics, want) {
		t.Errorf("topics %v, want %v", topics, want)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.entity_mentions WHERE content_id = $1 AND (entity_id = 'asiacell' OR entity_id IS NULL AND name LIKE 'شركة%')`, one.ContentID); n != 2 {
		t.Errorf("%d entities as known today, want 2", n)
	}

	// The AI is asked for the two others, and not for this one.
	if err := e.p.SubmitBatches(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.p.PollBatches(ctx); err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.analyses WHERE taken_at IS NULL AND content_id <> $1`, one.ContentID); n != 2 {
		t.Errorf("%d read by the AI, want 2", n)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.analyses`); n != 3 {
		t.Errorf("%d readings, want 3", n)
	}
	// One that comes in again unchanged is taken at once.
	four := comment(4, "عرض ممتاز")
	if _, err := e.s.SavePast(ctx, []store.PastReading{pastReading(e, four, model, core.Result{})}); err != nil {
		t.Fatal(err)
	}
	e.ingest(t, four)
	if err := e.p.TakePast(ctx, []string{four.ContentID, "fb:comment:unknown"}); err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.analysis_queue`); n != 0 {
		t.Errorf("%d still waiting", n)
	}
}

// TestPastToday: the models of the text routes and their fallbacks, once.
func TestPastToday(t *testing.T) {
	got := pipeline.PastToday(map[string]config.Route{core.RouteComment: {Model: "a", FallbackModel: "b"}, core.RoutePost: {Model: "a"},
		core.RouteEscalation: {Model: "c"}, core.RouteAudit: {Model: "d"}})
	if !slices.Equal(got.Models, []string{"a", "b", "c"}) || got.Prompt != prompt.PromptVersion || got.Schema != prompt.SchemaVersion {
		t.Errorf("%+v", got)
	}
}

// TestPastWaitingTwice: a post edited before it was read, so that it waits on
// both routes, takes its past reading once and waits on neither; the others of
// the same step aren't held up by it.
func TestPastWaitingTwice(t *testing.T) {
	e := setup(t, func(c *config.Analysis) {
		c.Past = config.AnalysisPast{Enabled: true, Apply: true, SweepEvery: time.Minute}
	})
	ctx := context.Background()
	model := e.p.Cfg.Routes[core.RouteComment].Model
	one, two := comment(1, "شبكة اسياسيل خايسة"), comment(2, "شكرا الكم")
	e.ingest(t, one, two)
	if _, err := e.s.DB.Exec(ctx, `INSERT INTO analysis.analysis_queue (content_id, route, created_at, thread_id, source_id, lane, priority, reason)
		SELECT content_id, $2, created_at, thread_id, source_id, lane, priority, 'edit' FROM analysis.analysis_queue WHERE content_id = $1`,
		one.ContentID, core.RoutePost); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.SavePast(ctx, []store.PastReading{pastReading(e, one, model, core.Result{}), pastReading(e, two, model, core.Result{})}); err != nil {
		t.Fatal(err)
	}
	if err := e.p.SweepPast(ctx); err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.analyses WHERE taken_from = 'archive' AND is_current`); n != 2 {
		t.Errorf("%d taken, want 2", n)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.analysis_queue`); n != 0 {
		t.Errorf("%d still waiting", n)
	}
}
