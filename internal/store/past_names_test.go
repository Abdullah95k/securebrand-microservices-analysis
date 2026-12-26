package store

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// TestReadTwice: the words of the texts for November's names come from the
// same texts' readings since; a text changed since, or one that took its
// past reading, says nothing.
func TestReadTwice(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	write := func(it *core.Item, es ...core.Entity) {
		t.Helper()
		if _, err := s.Ingest(ctx, []*core.Item{it}, plan); err != nil {
			t.Fatal(err)
		}
		if _, err := s.WriteResults(ctx, []ItemResult{{Item: *it, Route: core.RouteComment, InputHash: it.InputHash(), Prov: core.Provenance{Model: "haiku", AnalyzedAt: time.Now()},
			Result: core.Result{Sentiment: "neutral", Entities: es}}}, RequestOutcome{}); err != nil {
			t.Fatal(err)
		}
	}
	then := core.Entity{ID: "korek-telecom", Name: "Korek Telecom", Type: "brand"}
	november := func(r *PastReading) { r.Result.Entities, r.Prov.AnalyzedAt = []core.Entity{then}, at.AddDate(0, -1, 0) }
	for i := range 4 {
		it := comment(fmt.Sprintf("fb:comment:twice%d", i), "كورك", at, "a")
		savePast(t, s, pastOf(it, 1, november))
		write(it, core.Entity{Name: "كورك", Type: "brand"})
	}
	changed, taken, once := comment("fb:comment:changed", "قديم", at, "a"), comment("fb:comment:taken", "كورك", at, "a"), comment("fb:comment:once", "كورك", at, "a")
	savePast(t, s, pastOf(changed, 1, november), pastOf(taken, 1, november), pastOf(once, 1, november))
	write(comment("fb:comment:changed", "جديد", at, "a"), core.Entity{Name: "زين", Type: "brand"})
	write(taken, then)
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.analyses SET taken_from = 'archive', taken_at = now() WHERE content_id = $1`, taken.ContentID); err != nil {
		t.Fatal(err)
	}

	twice, err := s.ReadTwice(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(twice) != 4 || len(twice[0].Past) != 1 || twice[0].Past[0] != (entities.Named{ID: "korek-telecom", Name: "Korek Telecom", Type: "brand"}) ||
		len(twice[0].Now) != 1 || twice[0].Text != "كورك" || twice[0].Now[0] != (entities.Named{Name: "كورك", Type: "brand"}) || !twice[0].At.Equal(at.AddDate(0, -1, 0)) {
		t.Fatalf("%+v", twice)
	}
	past, err := s.PastEntities(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reg, err := s.LoadRegistry(ctx)
	if err != nil {
		t.Fatal(err)
	}
	since, err := s.PastSince(ctx)
	if err != nil {
		t.Fatal(err)
	}
	past, c := entities.LearnPast(reg, past, twice)
	if c.Texts != 4 || c.IDs != 4 || c.Spelling != 4 {
		t.Errorf("%+v", c)
	}
	if linked, err := s.RestoreEntities(ctx, entities.PlanPast(reg, past, since)); err != nil || linked != 4 {
		t.Errorf("%d linked, %v", linked, err)
	}
	if reg, err = s.LoadRegistry(ctx); err != nil || reg.Link("", "كورك") != "korek-telecom" || len(reg.Find("شبكة كورك ضعيفة")) != 1 {
		t.Errorf("the word of the texts doesn't find it: %v", err)
	}
	// Linked, the readings compare as the same.
	if twice, err = s.ReadTwice(ctx); err != nil {
		t.Fatal(err)
	}
	if _, c = entities.LearnPast(reg, past, twice); c.Same != 4 {
		t.Errorf("%+v", c)
	}
}

// TestRestoreEntities: the entities of November come back from the past
// readings: with their IDs, or as former IDs of what today's list has. What
// was named without an ID since is linked, and a client's brand is answered
// again with the former ID.
func TestRestoreEntities(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	n := 0
	read := func(hours, times int, es ...core.Entity) {
		t.Helper()
		var rs []PastReading
		for range times {
			n++
			it := comment(fmt.Sprintf("fb:comment:past%d", n), "نص", at, "a")
			rs = append(rs, pastOf(it, 1, func(r *PastReading) {
				r.Result.Entities, r.Prov.AnalyzedAt = es, at.Add(time.Duration(hours)*time.Hour)
			}))
		}
		savePast(t, s, rs...)
	}
	ent := func(id, name, typ string) core.Entity { return core.Entity{ID: id, Name: name, Type: typ} }
	// "كورك" was unknown first (20 times), then always korek-telecom's.
	read(0, 20, ent("", "كورك", "brand"))
	read(1, 12, ent("korek-telecom", "كورك", "brand"), ent("", "شخص ما", "person_public"))
	read(2, 3, ent("korek-telecom", "Korek", "organization"))
	read(2, 4, ent("basra-oil-company", "نفط البصرة", "organization"))
	// The word was the minister once, and mostly nobody.
	read(3, 1, ent("minister-of-oil", "الوزير", "position"))
	read(3, 3, ent("minister-of-oil", "وزير النفط", "position"))
	read(4, 9, ent("", "الوزير", "position"))
	read(5, 5, ent("ministry-of-oil", "وزارة النفط", "organization"))
	if _, err := s.SavePast(ctx, []PastReading{pastOf(comment("fb:comment:none", "x", at, "a"), 1, func(r *PastReading) { r.Result.Entities = nil })}); err != nil {
		t.Fatal(err)
	}

	past, err := s.PastEntities(ctx)
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(past, func(a, b entities.PastEntity) int { return b.Mentions - a.Mentions })
	if len(past) != 4 || past[0].ID != "korek-telecom" || past[0].Type != "brand" || past[0].Mentions != 15 || !past[0].First.Equal(at.Add(time.Hour)) {
		t.Fatalf("%+v", past)
	}
	got := map[string][2]int{}
	for _, e := range past {
		for _, sp := range e.Spellings {
			got[sp.Text] = [2]int{sp.Linked, sp.All}
		}
	}
	for text, want := range map[string][2]int{"كورك": {12, 12}, "Korek": {3, 3}, "نفط البصرة": {4, 4}, "الوزير": {1, 10}, "وزير النفط": {3, 3}} {
		if got[text] != want {
			t.Errorf("%s: %v, want %v", text, got[text], want)
		}
	}

	// Today: the oil company under another ID, a client's brand; the ministry
	// under one the curation gave; korek named in our own readings without an
	// ID, and a candidate.
	if _, err := s.ImportSeed(ctx, &entities.Seed{Entities: []entities.SeedEntity{{ID: "basra-oil", Name: "Basra Oil", NameAR: "نفط البصرة", Type: "brand"}}}, "seed"); err != nil {
		t.Fatal(err)
	}
	brand := Brand{Ref: "0198a000-0000-7000-8000-000000000001", Type: "brand", Name: "نفط البصرة"}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.tracked_brands (brand_ref, event_id, type, name, state, entity_id, decided_at, decided_by)
		VALUES ($1, gen_random_uuid()::text, 'brand', $2, 'linked', 'basra-oil', now() - interval '1 day', 'name')`, brand.Ref, brand.Name); err != nil {
		t.Fatal(err)
	}
	it := comment("fb:comment:now", "كورك ضعيف", time.Now().UTC().Add(-time.Hour), "b")
	if _, err := s.Ingest(ctx, []*core.Item{it}, plan); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriteResults(ctx, []ItemResult{{Item: *it, Route: core.RouteComment, InputHash: it.InputHash(), Prov: core.Provenance{Model: "haiku", AnalyzedAt: time.Now()},
		Result: core.Result{Sentiment: "negative", Entities: []core.Entity{ent("", "كورك", "brand"), ent("", "الوزير", "position")}}}}, RequestOutcome{}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddCandidates(ctx, []Candidate{{Surface: "كورك", Type: "brand", ContentID: it.ContentID}, {Surface: "الوزير", Type: "position", ContentID: it.ContentID}}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddCandidates(ctx, []Candidate{{Surface: "وزارة النفط", Type: "organization", ContentID: it.ContentID}}); err != nil {
		t.Fatal(err)
	}
	if err := s.DecideCandidate(ctx, textnorm.Normalize("وزارة النفط"), "organization", EntityDecision{Action: "approve", ID: "oil-ministry", Name: "Oil Ministry",
		NameAR: "وزارة النفط", By: "curator"}); err != nil {
		t.Fatal(err)
	}
	it2 := comment("fb:comment:now2", "وزارة النفط", time.Now().UTC().Add(-time.Hour), "b")
	if _, err := s.Ingest(ctx, []*core.Item{it2}, plan); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriteResults(ctx, []ItemResult{{Item: *it2, Route: core.RouteComment, InputHash: it2.InputHash(), Prov: core.Provenance{Model: "haiku", AnalyzedAt: time.Now()},
		Result: core.Result{Sentiment: "negative", Topics: []string{"@oil-ministry"}, Entities: []core.Entity{ent("oil-ministry", "وزارة النفط", "organization")}}}}, RequestOutcome{}); err != nil {
		t.Fatal(err)
	}
	restore := func() int {
		t.Helper()
		reg, err := s.LoadRegistry(ctx)
		if err != nil {
			t.Fatal(err)
		}
		since, err := s.PastSince(ctx)
		if err != nil {
			t.Fatal(err)
		}
		steps := entities.PlanPast(reg, past, since)
		named, err := s.NamedSince(ctx, since, steps)
		if err != nil {
			t.Fatal(err)
		}
		for i, st := range steps {
			if want := map[string]int{"korek-telecom": 1, "ministry-of-oil": 1}[st.Past.ID]; named[i] != want {
				t.Errorf("%s named %d times since, want %d", st.Past.ID, named[i], want)
			}
		}
		linked, err := s.RestoreEntities(ctx, steps)
		if err != nil {
			t.Fatal(err)
		}
		return linked
	}
	if linked := restore(); linked != 1 {
		t.Errorf("%d linked, want 1", linked)
	}
	for q, want := range map[string]int{
		`SELECT count(*) FROM analysis.entities WHERE entity_id = 'korek-telecom' AND status = 'active' AND name = 'Korek' AND name_ar = 'كورك'
			AND created_at = '2026-11-10 10:00:00+00'`: 1,
		`SELECT count(*) FROM analysis.entities WHERE entity_id = 'basra-oil-company' AND status = 'merged' AND merged_into = 'basra-oil'`:               1,
		`SELECT count(*) FROM analysis.entity_aliases WHERE entity_id = 'korek-telecom' AND source = 'archive' AND NOT ambiguous`:                        2,
		`SELECT count(*) FROM analysis.entity_mentions WHERE entity_id = 'korek-telecom' AND content_id = 'fb:comment:now'`:                              1,
		`SELECT count(*) FROM analysis.entity_mentions WHERE entity_id IS NULL AND content_id = 'fb:comment:now'`:                                        1,
		`SELECT count(*) FROM analysis.analyses WHERE content_id = 'fb:comment:now' AND topics @> ARRAY['@korek-telecom']`:                               1,
		`SELECT count(*) FROM analysis.entity_candidates WHERE status = 'accepted' AND resolved_entity_id = 'korek-telecom' AND resolved_by = 'archive'`: 1,
		`SELECT count(*) FROM analysis.entity_candidates WHERE status = 'pending'`:                                                                       1,
		`SELECT count(*) FROM analysis.entities WHERE entity_id = 'minister-of-oil' AND type = 'position' AND name_ar = 'وزير النفط'`:                    1,
		`SELECT count(*) FROM analysis.entity_aliases WHERE alias = 'الوزير'`:                                                                            0,
		`SELECT count(*) FROM analysis.entities WHERE entity_id = 'oil-ministry' AND merged_into = 'ministry-of-oil'`:                                    1,
		`SELECT count(*) FROM analysis.entities WHERE entity_id = 'ministry-of-oil' AND name = 'Oil Ministry' AND status = 'active'`:                     1,
		`SELECT count(*) FROM analysis.entity_mentions WHERE entity_id = 'ministry-of-oil' AND content_id = 'fb:comment:now2'`:                           1,
		`SELECT count(*) FROM analysis.analyses WHERE content_id = 'fb:comment:now2' AND topics = ARRAY['@ministry-of-oil']`:                             1,
		`SELECT count(*) FROM analysis.entity_aliases WHERE entity_id = 'oil-ministry'`:                                                                  0,
	} {
		if got := count(t, s, q); got != want {
			t.Errorf("%s: %d, want %d", q, got, want)
		}
	}
	reg, err := s.LoadRegistry(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"basra-oil-company": "basra-oil", "korek-telecom": "korek-telecom", "minister-of-oil": "minister-of-oil", "oil-ministry": "ministry-of-oil", "ministry-of-oil": "ministry-of-oil"} {
		if got := reg.Link(id, ""); got != want {
			t.Errorf("%s is %q today, want %q", id, got, want)
		}
	}
	if out := oneBrandAnswer(t, s); !slices.Equal(out.GetFormerEntityIds(), []string{"basra-oil-company"}) || out.GetEntityId() != "basra-oil" {
		t.Errorf("the client's brand: %+v", out)
	}
	// Once more changes nothing.
	before := count(t, s, `SELECT count(*) FROM analysis.entity_aliases`)
	if linked := restore(); linked != 0 || count(t, s, `SELECT count(*) FROM analysis.entity_aliases`) != before || count(t, s, `SELECT count(*) FROM analysis.entities`) != 6 {
		t.Errorf("a second run linked %d and changed the list", linked)
	}
}

// TestUndoRestored: an entity that came back although its name was refused
// goes off the list again, with all that was linked to it; one that a client
// follows stays.
func TestUndoRestored(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	ent := func(id, name string) core.Entity { return core.Entity{ID: id, Name: name, Type: "person_public"} }
	for i, e := range []core.Entity{ent("somebody", "فلان الفلاني"), ent("somebody", "فلان الفلاني"), ent("followed", "علان العلاني")} {
		savePast(t, s, pastOf(comment(fmt.Sprintf("fb:comment:past%d", i), "نص", at, "a"), 1, func(r *PastReading) {
			r.Result.Entities, r.Prov.AnalyzedAt = []core.Entity{e}, at
		}))
	}
	past, err := s.PastEntities(ctx)
	if err != nil {
		t.Fatal(err)
	}
	it := comment("fb:comment:now", "فلان", time.Now().UTC().Add(-time.Hour), "b")
	if _, err := s.Ingest(ctx, []*core.Item{it}, plan); err != nil {
		t.Fatal(err)
	}
	if err := s.AddCandidates(ctx, []Candidate{{Surface: "فلان الفلاني", Type: "person_public", ContentID: it.ContentID},
		{Surface: "علان العلاني", Type: "person_public", ContentID: it.ContentID}, {Surface: "Somebody", Type: "person_public", ContentID: it.ContentID}}); err != nil {
		t.Fatal(err)
	}
	var accepted func(id string) bool
	run := func(want map[string]entities.PastFate) {
		t.Helper()
		reg, err := s.LoadRegistry(ctx)
		if err != nil {
			t.Fatal(err)
		}
		since, err := s.PastSince(ctx)
		if err != nil {
			t.Fatal(err)
		}
		since.Accepted = accepted
		steps := entities.PlanPast(reg, past, since)
		for _, st := range steps {
			if st.Fate != want[st.Past.ID] {
				t.Errorf("%s: %s, want %s", st.Past.ID, st.Fate, want[st.Past.ID])
			}
		}
		if _, err := s.RestoreEntities(ctx, steps); err != nil {
			t.Fatal(err)
		}
	}
	// As the first version brought them back: before the refusal counted.
	run(map[string]entities.PastFate{"somebody": entities.PastNew, "followed": entities.PastNew})
	if _, err := s.WriteResults(ctx, []ItemResult{{Item: *it, Route: core.RouteComment, InputHash: it.InputHash(), Prov: core.Provenance{Model: "haiku", AnalyzedAt: time.Now()},
		Result: core.Result{Sentiment: "negative", Topics: []string{"economy", "@somebody"}, Entities: []core.Entity{ent("somebody", "فلان الفلاني")}}}}, RequestOutcome{}); err != nil {
		t.Fatal(err)
	}
	// The curation gives it one more name meanwhile: that doesn't keep it.
	if err := s.AddCandidates(ctx, []Candidate{{Surface: "ابو فلان", Type: "person_public", ContentID: it.ContentID}}); err != nil {
		t.Fatal(err)
	}
	if err := s.DecideCandidate(ctx, textnorm.Normalize("ابو فلان"), "person_public", EntityDecision{Action: "merge", Into: "somebody", By: "curator"}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE analysis.entity_candidates SET status = 'rejected', resolved_by = 'curator' WHERE surface IN ('فلان الفلاني', 'علان العلاني')`,
		`INSERT INTO analysis.clients (client_id, name) VALUES ('c', 'c')`,
		`INSERT INTO analysis.client_entities (client_id, entity_id, role) VALUES ('c', 'followed', 'self')`,
		`DELETE FROM analysis.rollup_dirty`,
	} {
		if _, err := s.DB.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	run(map[string]entities.PastFate{"somebody": entities.PastUndone, "followed": entities.PastSame})
	for q, want := range map[string]int{
		`SELECT count(*) FROM analysis.entities WHERE entity_id = 'somebody' AND status = 'rejected'`:                                                     1,
		`SELECT count(*) FROM analysis.entities WHERE entity_id = 'followed' AND status = 'active'`:                                                       1,
		`SELECT count(*) FROM analysis.entity_aliases WHERE entity_id = 'somebody'`:                                                                       0,
		`SELECT count(*) FROM analysis.entity_mentions WHERE content_id = 'fb:comment:now' AND entity_id IS NULL AND topics = '{economy}'`:                1,
		`SELECT count(*) FROM analysis.analyses WHERE content_id = 'fb:comment:now' AND topics = '{economy}'`:                                             1,
		`SELECT count(*) FROM analysis.rollup_dirty`:                                                                                                      1,
		`SELECT count(*) FROM analysis.entity_candidates WHERE status = 'rejected' AND surface = 'فلان الفلاني'`:                                          1,
		`SELECT count(*) FROM analysis.entity_candidates WHERE status = 'pending' AND surface IN ('Somebody', 'ابو فلان') AND resolved_entity_id IS NULL`: 2,
	} {
		if got := count(t, s, q); got != want {
			t.Errorf("%s: %d, want %d", q, got, want)
		}
	}
	// Once more: it is one of the refused now, and stays off.
	run(map[string]entities.PastFate{"somebody": entities.PastRefused, "followed": entities.PastSame})
	if n := count(t, s, `SELECT count(*) FROM analysis.entities WHERE status = 'active'`); n != 1 {
		t.Errorf("%d entities, want 1", n)
	}
	// A person accepts it: on the list again, with its ID, and it stays.
	accepted = func(id string) bool { return id == "somebody" }
	run(map[string]entities.PastFate{"somebody": entities.PastNew, "followed": entities.PastSame})
	accepted = nil
	run(map[string]entities.PastFate{"somebody": entities.PastSame, "followed": entities.PastSame})
	if n := count(t, s, `SELECT count(*) FROM analysis.entity_candidates WHERE status = 'accepted' AND resolved_by = 'owner' AND resolved_entity_id = 'somebody'`); n != 1 {
		t.Errorf("%d names accepted by a person, want 1", n)
	}
}
