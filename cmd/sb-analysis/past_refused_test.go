package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// TestPastRefused: the team's list of the refused ones, people first, and
// bringing one back by its ID.
func TestPastRefused(t *testing.T) {
	db := testenv.Postgres(t)
	ctx := context.Background()
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	st := store.New(db, time.UTC)
	var rs []store.PastReading
	add := func(times int, id, name, typ string) {
		for range times {
			rs = append(rs, store.PastReading{ContentID: fmt.Sprintf("fb:comment:%d", len(rs)), InputHash: make([]byte, 32), Version: 1, Route: core.RouteComment,
				Prov:   core.Provenance{Model: "haiku", AnalyzedAt: time.Now().Add(-time.Hour)},
				Result: core.Result{Entities: []core.Entity{{ID: id, Name: name, Type: typ}}}})
		}
	}
	add(2, "seldom-one", "فلان الفلاني", "person_public")
	add(5, "often-one", "علان العلاني", "person_public")
	add(9, "oil-minister", "وزير النفط", "position")
	add(4, "korek-telecom", "كورك", "brand")
	if _, err := st.SavePast(ctx, rs); err != nil {
		t.Fatal(err)
	}
	refuse := func(name, typ, by string) {
		t.Helper()
		if _, err := db.Exec(ctx, `INSERT INTO analysis.entity_candidates (norm, type, surface, status, resolved_by, resolved_at)
			VALUES ($1, $2, $3, 'rejected', $4, '2026-12-24 12:00+00')`, textnorm.Normalize(name), typ, name, by); err != nil {
			t.Fatal(err)
		}
	}
	refuse("فلان الفلاني", "person_public", "owner")
	refuse("علان العلاني", "person_public", "haiku")
	refuse("وزير النفط", "position", "haiku")
	list := func() string {
		t.Helper()
		var b strings.Builder
		if err := printPastRefused(ctx, &b, st); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	out, at := list(), 0
	for _, w := range []string{"People: 2 refused since", "علان العلاني (person_public)", "named 5 times in the past readings, 0 times since",
		`refused as "علان العلاني" by the curation (haiku), 2026-12-24 12:00`, "refused --accept often-one", "فلان الفلاني (person_public)", "by a person, 2026",
		"The rest: 1 refused since", "وزير النفط (position)", "--accept oil-minister"} {
		i := strings.Index(out[at:], w)
		if i < 0 {
			t.Fatalf("no %q, in this order, in:\n%s", w, out)
		}
		at += i
	}
	if strings.Contains(out, "korek") {
		t.Errorf("one that wasn't refused is listed:\n%s", out)
	}
	accept := func(ids ...string) (string, error) {
		var b strings.Builder
		err := acceptPast(ctx, &b, st, ids)
		return b.String(), err
	}
	// One ID that isn't a refused one's: nothing changes.
	if _, err := accept("often-one", "korek-telecom"); err == nil || !strings.HasPrefix(err.Error(), "1 of the 2 IDs") {
		t.Errorf("%v", err)
	}
	got, err := accept("often-one", " seldom-one")
	if err != nil || got != "done: 2 accepted; 0 names in this database's own readings got an ID\n" {
		t.Fatalf("%q, %v", got, err)
	}
	if out := list(); !strings.Contains(out, "People: 0 refused since") || !strings.Contains(out, "The rest: 1 refused since") {
		t.Errorf("after accepting:\n%s", out)
	}
	// The names step leaves them on the list, and brings the others back.
	var b strings.Builder
	if err := pastNames(ctx, &b, st, true); err != nil {
		t.Fatal(err)
	}
	var n, names int
	if err := db.QueryRow(ctx, `SELECT count(*) FILTER (WHERE entity_id IN ('often-one', 'seldom-one')), count(*) FROM analysis.entities WHERE status = 'active'`).Scan(&n, &names); err != nil {
		t.Fatal(err)
	}
	if n != 2 || names != 3 {
		t.Errorf("%d of the accepted on the list of %d:\n%s", n, names, b.String())
	}
}
