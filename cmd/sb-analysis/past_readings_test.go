package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
)

// TestPastCopy: of each item the newest reading is kept, or left out for a
// reason that is counted; topics this database never had are counted too.
func TestPastCopy(t *testing.T) {
	db := testenv.Postgres(t)
	ctx := context.Background()
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	st := store.New(db, time.UTC)
	reading := func(id string, version int64, edit func(*archive.Reading)) archive.Reading {
		r := archive.Reading{ContentID: id, Version: version, InputHash: bytes.Repeat([]byte{7}, 32), Route: core.RouteComment,
			Prov:   core.Provenance{Model: "haiku", PromptVersion: "p5", SchemaVersion: "s5", AnalyzedAt: time.Now()},
			Result: core.Result{Sentiment: "neutral", Topics: []string{"services.internet"}}}
		if edit != nil {
			edit(&r)
		}
		return r
	}
	rs := []archive.Reading{
		reading("fb:comment:1", 1, nil),
		reading("fb:comment:1", 3, func(r *archive.Reading) { r.Audit = true }),
		reading("fb:comment:1", 2, func(r *archive.Reading) { r.Result.Topics = []string{"november.a", "november.b", "@asiacell"} }),
		reading("fb:post:1", 1, func(r *archive.Reading) { r.Result.Topics = []string{"november.a"} }),
		reading("yt:comment:1", 1, nil),
		// Its newest reading can't be used, so none is.
		reading("fb:comment:2", 1, nil),
		reading("fb:comment:2", 2, func(r *archive.Reading) { r.EntityIDs = []string{"zain", "careem"} }),
		reading("fb:comment:3", 1, func(r *archive.Reading) { r.Prov.PromptVersion = "p4" }),
		reading("fb:comment:4", 1, func(r *archive.Reading) { r.Prov.SchemaVersion = "s4" }),
		reading("fb:comment:5", 1, func(r *archive.Reading) { r.Prov.Model = "of then" }),
		reading("fb:comment:6", 1, func(r *archive.Reading) { r.Result.Refused = true }),
		reading("fb:comment:7", 1, func(r *archive.Reading) { r.InputHash = nil }),
		reading("fb:comment:8", 1, func(r *archive.Reading) { r.Audit = true }),
	}
	run := func(dry bool) string {
		t.Helper()
		c := &pastCopy{store: st, today: store.PastToday{Prompt: "p5", Schema: "s5", Models: []string{"haiku"}}, leaveOut: []string{"careem", "baly"},
			topics: map[string]bool{"services.internet": true}, dryRun: dry}
		if err := c.add(ctx, rs); err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		if err := c.print(&b, "2026-11-01", "2026-12-01", 99); err != nil {
			t.Fatal(err)
		}
		if err := printPastHeld(ctx, &b, st); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	has := func(out string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(out, w) {
				t.Errorf("no %q in:\n%s", w, out)
			}
		}
	}
	has(run(true), "would be kept (--dry-run): 1 posts, 2 comments", "  none\n")
	out := run(false)
	has(out, "13 read (99 rows read there)", "kept: 1 posts, 2 comments", "left out: 2 items, "+pastOlder, "left out: 1 items, "+pastModel,
		"left out: 1 items, "+pastRefused, "left out: 1 items, "+pastNoHash, "left out: 1 items, "+pastLeaveOut,
		"topics this database never had: 2, named by 2 of the readings kept", "fb comment: 1, taken 0", "fb post: 1, taken 0", "yt comment: 1, taken 0")
	if strings.Contains(out, "november") {
		t.Errorf("a topic is named:\n%s", out)
	}
	var version int
	if err := db.QueryRow(ctx, `SELECT source_version FROM analysis.past_readings WHERE content_id = 'fb:comment:1'`).Scan(&version); err != nil || version != 2 {
		t.Errorf("version %d kept, want 2: %v", version, err)
	}
	has(run(false), "fb comment: 1, taken 0") // once more changes nothing
}

// TestPastNames: the names are counted first and brought back only when told
// to; no name and no ID is printed.
func TestPastNames(t *testing.T) {
	db := testenv.Postgres(t)
	ctx := context.Background()
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	st := store.New(db, time.UTC)
	var rs []store.PastReading
	for _, id := range []string{"1", "2", "3", "4"} {
		rs = append(rs, store.PastReading{ContentID: "fb:comment:" + id, InputHash: bytes.Repeat([]byte{7}, 32), Version: 1, Route: core.RouteComment,
			Prov:   core.Provenance{Model: "haiku", AnalyzedAt: time.Now()},
			Result: core.Result{Entities: []core.Entity{{ID: "korek-telecom", Name: "كورك", Type: "brand"}, {ID: "someone", Name: "فلان", Type: "person_public"}}}})
	}
	if _, err := st.SavePast(ctx, rs); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO analysis.entity_candidates (norm, type, surface, status) VALUES ('فلان', 'person_public', 'فلان', 'rejected')`); err != nil {
		t.Fatal(err)
	}
	run := func(apply bool) string {
		t.Helper()
		var b strings.Builder
		if err := pastNames(ctx, &b, st, apply); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	for i, c := range []struct {
		apply bool
		want  []string
	}{
		{false, []string{"       2 entities,         8 and         0 times: all (today's list has 0)", "       1 entities,         4 and         0 times: not known today",
			"       1 entities,         4 and         0 times: left out: the name was refused since",
			"         1 person_public, 4 times; of these only by a word of the texts, not by the list's own name: 0, 0 times", "nothing changed"}},
		{false, []string{"(today's list has 0)"}},
		{true, []string{"done: today's list has 1; 0 names"}},
		{true, []string{"       1 entities,         4 and         0 times: known today by the same ID", "       0 entities,         0 and         0 times: not known today", "done: today's list has 1"}},
		// Refused since it came back.
		{true, []string{"       1 entities,         4 and         0 times: came back although the name was refused since", "         1 brand, 4 times; of these", "done: today's list has 0"}},
		{false, []string{"       2 entities,         8 and         0 times: left out: the name was refused since", "       0 entities,         0 and         0 times: came back"}},
	} {
		if i == 4 {
			if _, err := db.Exec(ctx, `INSERT INTO analysis.entity_candidates (norm, type, surface, status) VALUES ('كورك', 'brand', 'كورك', 'rejected')`); err != nil {
				t.Fatal(err)
			}
		}
		out := run(c.apply)
		for _, w := range c.want {
			if !strings.Contains(out, w) {
				t.Errorf("no %q in:\n%s", w, out)
			}
		}
		if strings.Contains(out, "korek") || strings.Contains(out, "كورك") || strings.Contains(out, "فلان") {
			t.Errorf("a name is printed:\n%s", out)
		}
	}
}
