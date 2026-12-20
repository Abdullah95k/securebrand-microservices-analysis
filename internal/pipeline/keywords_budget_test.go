package pipeline_test

import (
	"context"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// TestKeywordsBudgetLine: with a keyword list, the keyword variants have
// their own daily cap (analysis.keywords.route.daily_usd) inside the day's
// budget; the analysis routes don't share it. Without a list there is no
// such line.
func TestKeywordsBudgetLine(t *testing.T) {
	ctx := context.Background()
	e := setup(t, func(c *config.Analysis) {
		c.Budget.DailyUSD = 60
		c.Keywords.File = "/keywords.tsv"
		c.Keywords.Route.DailyUSD = 0.01
	})
	for _, tc := range []struct {
		route string
		est   float64
		want  bool
	}{{core.RouteKeywords, 0.02, false}, {core.RouteKeywords, 0.005, true}, {core.RouteComment, 0.02, true}} {
		if ok, err := e.p.Budget.Allow(ctx, tc.route, tc.est, false); err != nil || ok != tc.want {
			t.Errorf("%s at $%v: allowed %v (%v), want %v", tc.route, tc.est, ok, err, tc.want)
		}
	}
	off := setup(t, func(c *config.Analysis) {
		c.Budget.DailyUSD = 60
		c.Keywords.Route.DailyUSD = 0.01
	})
	if ok, err := off.p.Budget.Allow(ctx, core.RouteKeywords, 0.02, false); err != nil || !ok {
		t.Errorf("no list: allowed %v (%v)", ok, err)
	}
}
