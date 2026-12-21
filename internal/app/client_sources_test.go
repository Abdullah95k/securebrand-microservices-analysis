package app_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// TestClientSourcesLog: the report's log line is valid JSON with counts
// only; comments are "not yet measured" (never 0 or NaN) until the comment
// network covers a whole day, and the cost is then labelled posts only.
func TestClientSourcesLog(t *testing.T) {
	line := func(r store.ClientSourcesReport) map[string]any {
		t.Helper()
		var b bytes.Buffer
		slog.New(slog.NewJSONHandler(&b, nil)).Info("x", app.ClientSourcesLog(r)...)
		var m map[string]any
		if err := json.Unmarshal(b.Bytes(), &m); err != nil {
			t.Fatalf("%v: %s", err, b.String())
		}
		return m
	}
	r := store.ClientSourcesReport{Days: 30, Orgs: make([]store.OrgSourcesCounts, 2),
		Total:  store.SourcesCounts{Pages: 4, NotCollected: 1, Ours: 1, PostsPerDay: 0.3, USDPerDay: 0.001},
		Routes: []store.RouteCost{{Route: "comment", USDPerItem: 0.001, Basis: "real-time"}, {Route: "post", Basis: "none"}}}
	m := line(r)
	if m["comments"] != "not yet measured" || m["comment_days"] != 0.0 || m["est_usd_per_day_posts_only"] != 0.0 ||
		m["comments_per_day"] != nil || m["est_usd_per_day"] != nil || m["with_comments"] != nil {
		t.Errorf("not measured: %v", m)
	}
	if m["pages"] != 4.0 || m["no_collection_yet"] != 1.0 || m["organisations"] != 2.0 || m["comment_basis"] != "real-time" ||
		m["usd_per_comment"] != 0.001 || m["post_basis"] != "none" {
		t.Errorf("counts: %v", m)
	}
	r.CommentDays, r.Total.WithComments, r.Total.CommentsPerDay, r.Total.USDPerDay = 9, 3, 2.5, 0.0123
	m = line(r)
	if m["comments"] != nil || m["comment_days"] != 9.0 || m["comments_per_day"] != 2.5 || m["est_usd_per_day"] != 0.01 ||
		m["with_comments"] != 3.0 {
		t.Errorf("measured: %v", m)
	}
}
