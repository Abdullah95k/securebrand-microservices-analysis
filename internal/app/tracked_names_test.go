package app_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// TestNamesWarnings: an empty set warns while it is held; one that lost
// more than half of the names before it, for a day; no set yet, neither.
func TestNamesWarnings(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for name, c := range map[string]struct {
		st            store.NameSetState
		empty, halved float64
	}{
		"no set yet":     {store.NameSetState{}, 0, 0},
		"the first set":  {store.NameSetState{EventID: "e", Names: 3, StoredAt: now}, 0, 0},
		"half gone":      {store.NameSetState{EventID: "e", Names: 2, Before: 4, Lost: 2, StoredAt: now}, 0, 0},
		"more than half": {store.NameSetState{EventID: "e", Names: 1, Before: 4, Lost: 3, StoredAt: now.Add(-23 * time.Hour)}, 0, 1},
		"a day later":    {store.NameSetState{EventID: "e", Names: 1, Before: 4, Lost: 3, StoredAt: now.Add(-24 * time.Hour)}, 0, 0},
		"all replaced":   {store.NameSetState{EventID: "e", Names: 4, Before: 4, Lost: 4, StoredAt: now}, 0, 1},
		"empty":          {store.NameSetState{EventID: "e", Before: 4, Lost: 4, StoredAt: now.Add(-48 * time.Hour)}, 1, 0},
	} {
		app.NamesWarnings(c.st, now)
		empty, halved := testutil.ToFloat64(ametrics.NamesWarning.WithLabelValues("empty")), testutil.ToFloat64(ametrics.NamesWarning.WithLabelValues("halved"))
		if empty != c.empty || halved != c.halved || testutil.ToFloat64(ametrics.Names) != float64(c.st.Names) {
			t.Errorf("%s: empty %v, halved %v", name, empty, halved)
		}
	}
}

// TestTrackedNamesLog: the report's log line is valid JSON; days not
// counted and a cost not measured are left out, never 0 or NaN.
func TestTrackedNamesLog(t *testing.T) {
	line := func(r store.NamesReport) map[string]any {
		t.Helper()
		var b bytes.Buffer
		slog.New(slog.NewJSONHandler(&b, nil)).Info("x", app.TrackedNamesLog(r)...)
		var m map[string]any
		if err := json.Unmarshal(b.Bytes(), &m); err != nil {
			t.Fatalf("%v: %s", err, b.String())
		}
		return m
	}
	r := store.NamesReport{Set: store.NameSetState{EventID: "e", Names: 2}, Lines: []store.NameLine{
		{Place: 0, Checked: store.NameTotals{Comments: 10_000, Named: 5}}, {Place: 1, Checked: store.NameTotals{Comments: 10_000, Named: 500}}}}
	m := line(r)
	if m["names"] != 2.0 || m["days"] != 0.0 || m["extra_per_day"] != nil || m["est_usd_per_day"] != nil || m["usd_per_comment"] != nil ||
		m["over_1_percent"] != 1.0 || m["over_1_percent_places"].([]any)[0] != 1.0 {
		t.Errorf("%v", m)
	}
	r.Days, r.Total, r.PerComment = 2, store.NameTotals{Comments: 100, Named: 9, Extra: 5}, 0.01
	if m = line(r); m["comments_per_day"] != 50.0 || m["named_per_day"] != 4.5 || m["extra_per_day"] != 2.5 || m["est_usd_per_day"] != 0.03 {
		t.Errorf("%v", m)
	}
}
