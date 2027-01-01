package pipeline_test

import (
	"context"
	"errors"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/registry"
)

// TestNoCreditKeepsTries: while the provider's account has no credit, texts
// wait with every try left, whichever way they go, and nobody claims them in
// vain. They are read once it has some again.
func TestNoCreditKeepsTries(t *testing.T) {
	ctx := context.Background()
	refused := &provider.Error{Status: 400, NoCredit: true, Err: errors.New("credit balance is too low")}
	for _, tc := range []struct {
		name string
		lane string
		// refuse makes the provider refuse, run does the lane's round.
		refuse func(e *env, err error)
		run    func(e *env) error
	}{
		{"in real time", core.LaneRealtime, func(e *env, err error) {
			e.primary.Fail = func(provider.Request) error { return err }
		}, func(e *env) error { _, err := e.p.RealtimeOnce(ctx); return err }},
		{"batch not taken", core.LaneBatch, func(e *env, err error) {
			e.primary.Submitting = func(int64, int) error { return err }
		}, func(e *env) error {
			_ = e.p.SubmitBatches(ctx) // says that it wasn't taken
			return e.p.PollBatches(ctx)
		}},
		{"batch taken, its requests refused", core.LaneBatch, func(e *env, err error) {
			e.primary.Fail = func(provider.Request) error { return err }
		}, func(e *env) error { return errors.Join(e.p.SubmitBatches(ctx), e.p.PollBatches(ctx)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// One more try would be the last.
			e := setup(t, func(c *config.Analysis) { c.Grouping.MaxItems, c.Limits.MaxAttempts = 1, 1 })
			e.ingest(t, comment(1, "الخدمة ممتازة جدا"), comment(2, "الانترنت بطيء اليوم"))
			if _, err := e.s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET lane = $1`, tc.lane); err != nil {
				t.Fatal(err)
			}
			tc.refuse(e, refused)
			due := func() {
				t.Helper()
				if _, err := e.s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET not_before = now()`); err != nil {
					t.Fatal(err)
				}
			}
			for range 3 {
				due()
				if err := tc.run(e); err != nil {
					t.Fatal(err)
				}
			}
			if n := e.count(t, `SELECT count(*) FROM analysis.analysis_queue WHERE attempts = 0 AND request_id IS NULL AND lease_until IS NULL`); n != 2 {
				t.Fatalf("%d wait with every try left, want 2", n)
			}
			if n := e.count(t, `SELECT count(*) FROM analysis.dead_letters`); n != 0 {
				t.Fatalf("%d given up", n)
			}
			if n := e.count(t, `SELECT count(*) FROM analysis.provider_requests WHERE status <> 'failed'`); n != 0 {
				t.Errorf("%d requests still count against the budget", n)
			}
			if n := e.count(t, `SELECT count(*) FROM analysis.provider_requests`); n > 2 {
				t.Errorf("%d requests made ready, want those of the first round only", n)
			}
			if !e.p.Providers.NoCredit("primary") {
				t.Error("the provider isn't known to have no credit")
			}

			// Topped up, and time to ask again (here: a registry that knows
			// nothing of it).
			tc.refuse(e, nil)
			e.primary.Submitting = nil
			reg, _ := registry.New(nil)
			reg.Add("primary", e.primary, true, 0)
			e.p.Providers = reg
			due()
			if err := tc.run(e); err != nil {
				t.Fatal(err)
			}
			if n := e.count(t, `SELECT count(*) FROM analysis.analysis_queue`); n != 0 {
				t.Errorf("%d not read after the top-up", n)
			}
		})
	}
}
