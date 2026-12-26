package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// TestRestoreTopics: an earlier list's decisions come back in one step, with
// the stored readings, the names and the published changes; the plan alone
// changes nothing, and a second run finds nothing to do.
func TestRestoreTopics(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	tax, err := taxonomy.Load("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ImportTaxonomy(ctx, tax, "seed"); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	propose := func(en, parent string) string {
		t.Helper()
		ids, err := s.ResolveTopics(ctx, [][]core.TopicProposal{{{EN: en, Parent: parent}}}, nil)
		if err != nil || len(ids[0]) > 1 {
			t.Fatalf("%v %v", ids, err)
		}
		return strings.Join(ids[0], "")
	}
	// Since: one approved under another area, one proposed again under the
	// same ID, one refused then, one that was merged then, and one that a
	// person approved under another area.
	fuel, queues, gossip, cuts := propose("Fuel shortage", "services"), propose("Fuel queues", "economy"), propose("Star gossip", "other"), propose("Power cuts", "services")
	if _, err := s.ApplyTopicDecisions(ctx, []TopicDecision{{ID: fuel, Action: "approve"}}, "test"); err != nil {
		t.Fatal(err)
	}
	bread := propose("Bread prices", "services")
	if _, err := s.ApplyTopicDecisions(ctx, []TopicDecision{{ID: bread, Action: "approve"}}, "owner approve"); err != nil {
		t.Fatal(err)
	}
	november := func(topics ...string) func(*PastReading) {
		return func(r *PastReading) { r.Result.Topics, r.Prov.AnalyzedAt = topics, at.AddDate(0, -1, 0) }
	}
	for i, r := range []struct{ past, now []string }{
		{[]string{"economy", "economy.fuel_shortage", "@asiacell"}, []string{fuel, "@asiacell"}},
		{[]string{"economy.fuel_shortage", "economy.fuel_shortage.lines"}, []string{gossip, "economy"}},
		{[]string{"economy.fuel_shortage"}, []string{cuts}},
		{[]string{"economy.rare"}, nil},
	} {
		it := comment(fmt.Sprintf("fb:comment:%d", i), fmt.Sprintf("نص %d", i), at, "a")
		if i == 0 {
			it.ContentID, it.Kind = "fb:post:0", core.KindPost
		}
		if _, err := s.Ingest(ctx, []*core.Item{it}, plan); err != nil {
			t.Fatal(err)
		}
		write(t, s, it, core.Result{Topics: r.now})
		savePast(t, s, pastOf(it, 1, november(r.past...)))
	}

	uses, err := s.TopicUses(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(uses["economy.fuel_shortage"], uses["economy"], uses[fuel], uses["@asiacell"]); got != "3 2 1 0" {
		t.Errorf("uses %s: %v", got, uses)
	}
	twice, err := s.TopicsReadTwice(ctx)
	if err != nil || len(twice) != 4 {
		t.Fatalf("%d read twice: %v", len(twice), err)
	}
	for _, x := range twice {
		if x.Post && fmt.Sprint(x.Past, x.Now) != fmt.Sprintf("[economy economy.fuel_shortage @asiacell] [%s @asiacell]", fuel) {
			t.Errorf("the post read twice: %+v", x)
		}
	}

	then := []taxonomy.Decided{
		{ID: "economy.fuel_shortage", Parent: "economy", EN: "Fuel shortage", AR: "شحة الوقود", Status: TopicActive},
		{ID: "economy.fuel_shortage.lines", Parent: "economy.fuel_shortage", EN: "Station lines", Status: TopicActive},
		{ID: "economy.fuel_queues", Parent: "economy", EN: "Fuel queues", Status: TopicActive},
		{ID: "economy.rare", Parent: "economy", EN: "Rare coins", Status: TopicActive},
		{ID: "economy.bread_prices", Parent: "economy", EN: "Bread prices", Status: TopicActive},
		{ID: "services.power_cuts", Parent: "services", EN: "Power cuts", AR: "انقطاع الكهرباء", Status: TopicMerged, Into: "services.electricity"},
		{ID: "economy.petrol", Parent: "economy", EN: "No petrol", Status: TopicMerged, Into: "economy.fuel_shortage"},
		{ID: "other.star_gossip", Parent: "other", EN: "Star gossip", Status: TopicRejected},
	}
	before := count(t, s, `SELECT count(*) FROM analysis.topics`)
	if _, err := s.PlanTopics(ctx, then, uses); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.topics`); n != before {
		t.Fatalf("the plan changed the list: %d topics, had %d", n, before)
	}
	published := len(outboxOf(t, s, topics.AnalysisTopic, func() *analysisv1.TopicUpdate { return &analysisv1.TopicUpdate{} }))

	_, version, err := s.RestoreTopics(ctx, then, uses, 2, 5)
	if err != nil || version == "" {
		t.Fatalf("%q %v", version, err)
	}
	now := map[string]string{}
	all, err := decidedTopics(ctx, s.DB, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range all {
		now[d.ID] = strings.TrimSpace(d.Status + " " + d.Into)
	}
	for id, want := range map[string]string{
		"economy.fuel_shortage": "active", fuel: "merged economy.fuel_shortage",
		bread: "active", "economy.bread_prices": "merged " + bread, // a person's decision stays
		"economy.fuel_shortage.lines": "candidate", // one reading: waits
		queues:                        "candidate", "economy.rare": "candidate",
		"services.power_cuts": "merged services.electricity", "economy.petrol": "merged economy.fuel_shortage", gossip: "rejected",
	} {
		if now[id] != want {
			t.Errorf("%s is %q, want %q", id, now[id], want)
		}
	}
	list, err := s.LoadTaxonomy(ctx)
	if err != nil || list.Version != version || !list.Valid("economy.fuel_shortage") || list.Valid(fuel) {
		t.Errorf("the list %v: %v", list, err)
	}
	for id, want := range map[string]string{"fb:post:0": "economy.fuel_shortage,@asiacell", "fb:comment:1": "economy", "fb:comment:2": "services.electricity"} {
		var got []string
		if err := s.DB.QueryRow(ctx, `SELECT topics FROM analysis.analyses WHERE content_id = $1 AND is_current`, id).Scan(&got); err != nil || strings.Join(got, ",") != want {
			t.Errorf("%s has %v, want %s: %v", id, got, want, err)
		}
	}
	// The names of then have their answer without the AI.
	for en, want := range map[string]string{"no petrol": "economy.fuel_shortage", "gossip star": "", "power cuts": "services.electricity"} {
		if got := propose(en, "other"); got != want {
			t.Errorf("%q becomes %q, want %q", en, got, want)
		}
	}
	events := outboxOf(t, s, topics.AnalysisTopic, func() *analysisv1.TopicUpdate { return &analysisv1.TopicUpdate{} })[published:]
	if len(events) != 6 {
		t.Errorf("%d changes published, want 6 (none for those that wait): %v", len(events), events)
	}
	for _, e := range events {
		if e.TaxonomyVersion != version {
			t.Errorf("published with version %s: %v", e.TaxonomyVersion, e)
		}
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.topics WHERE source = 'archive'`); n != 8 {
		t.Errorf("%d topics can be told by their source, want 8", n)
	}

	// Again: only those that wait are gone over, and nothing changes.
	if _, v, err := s.RestoreTopics(ctx, then, uses, 2, 5); err != nil || v != "" {
		t.Errorf("a second run made version %q: %v", v, err)
	}

	// One that waits is on nobody's list for its readings of then. Once
	// enough new items propose it, it is.
	rows, err := s.Topics(ctx, TopicCandidate, 5)
	if err != nil || len(rows) != 0 {
		t.Fatalf("waiting for a decision: %+v %v", rows, err)
	}
	for range 5 {
		propose("rare coins", "economy")
	}
	if rows, err = s.Topics(ctx, TopicCandidate, 5); err != nil || len(rows) != 1 || rows[0].ID != "economy.rare" || rows[0].Source != PastArchive {
		t.Errorf("after 5 proposals: %+v %v", rows, err)
	}
	if names, tops, err := s.WaitingCandidates(ctx, 5, 5); err != nil || names != 0 || tops != 1 {
		t.Errorf("%d names and %d topics wait, want 0 and 1: %v", names, tops, err)
	}
}
