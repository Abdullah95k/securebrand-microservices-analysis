package app_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/types/known/timestamppb"

	contracts "github.com/abdullah95k/securebrand-contracts"
	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	portalv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/portal/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// TestKeywordActionsEndToEnd: with analysis.keywords.discover.actions on,
// the ingest role reads portal.keyword_actions.v1 in its own consumer
// group. Our admin's add pins a new term, which the relay puts on
// analysis.keyword_overrides.v1 (set by that action) and
// analysis.discovered_keywords.v1, both passing the contract's checks; an
// organisation user's pin is refused and kept; a record that fails the
// contract is passed over.
func TestKeywordActionsEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	e := newE2E(t, ctx, []string{"content"})
	a := e.app
	if _, err := a.Store.SyncKeywords(ctx, []store.Keyword{{ID: contracts.KeywordID("zain-iraq", "ar", "زين"), Keyword: "زين",
		Group: "zain-iraq", Language: "ar"}}); err != nil {
		t.Fatal(err)
	}
	e.cfg.Analysis.Keywords.Discover.Actions.Enabled = true
	a.Store.KeywordOutcomes = true // analysis.keywords.discover.actions.outcomes
	e.cfg.Analysis.Keywords.Discover.Actions.ConsumerGroup = fmt.Sprintf("analysis-keyword-actions-%d", rand.Int64N(1<<30))
	pf := fakePlatform{t: t, prod: e.prod}
	at := timestamppb.New(time.Now().Add(-time.Minute))
	add := &portalv1.KeywordAction{EventId: "e1", ActionId: uuid.NewString(), Action: portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_ADD,
		OccurredAt: at, ActorUserId: "u1", ActorRole: portalv1.ActorRole_ACTOR_ROLE_STAFF_ADMIN, ActorEntityId: conformance.StaffEntity,
		Surface: "staff_console", ClientBuild: "e2e", Spelling: "#زين_الجديد", Group: "zain-iraq", Language: "ar", Reason: "launch"}
	org := &portalv1.KeywordAction{EventId: "e2", ActionId: uuid.NewString(), Action: portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_PIN,
		OccurredAt: at, ActorUserId: "u2", ActorRole: portalv1.ActorRole_ACTOR_ROLE_ORG_MEMBER, ActorEntityId: "org:zain",
		Surface: "portal", ClientBuild: "e2e", KeywordId: contracts.KeywordID("zain-iraq", "ar", "#زين_الجديد")}
	bad := &portalv1.KeywordAction{EventId: "e3", ActionId: "not-a-uuid", Action: portalv1.KeywordActionType_KEYWORD_ACTION_TYPE_REMOVE,
		OccurredAt: at}
	for _, m := range []*portalv1.KeywordAction{add, org, bad} {
		pf.send(ctx, topics.PortalKeywordActions, m.GetActionId(), m)
	}
	stop := e.run(t, ctx, "ingest", "relay")
	defer stop()
	waitFor(t, ctx, func() bool { return count(t, a, `SELECT count(*) FROM analysis.keyword_actions`) == 2 })
	if n := count(t, a, fmt.Sprintf(`SELECT count(*) FROM analysis.keyword_actions WHERE (action_id = '%s' AND outcome = 'applied')
		OR (action_id = '%s' AND outcome = 'refused_organisation')`, add.GetActionId(), org.GetActionId())); n != 2 {
		t.Fatal("the add is not applied, or the organisation's pin not refused")
	}

	// Each is answered (the record without a well-formed ID can't be).
	want := map[string]analysisv1.KeywordActionResult{add.GetActionId(): analysisv1.KeywordActionResult_KEYWORD_ACTION_RESULT_APPLIED,
		org.GetActionId(): analysisv1.KeywordActionResult_KEYWORD_ACTION_RESULT_REFUSED}
	for _, r := range consume(t, ctx, e.brokers, e.cfg.Kafka.TopicPrefix+topics.AnalysisKeywordActionOutcomes, 2) {
		var m analysisv1.KeywordActionOutcome
		decode(t, r, &m)
		if err := conformance.KeywordActionOutcome(&m, conformance.Options{Production: true}); err != nil {
			t.Fatalf("outcome: %v", err)
		}
		if res, ok := want[string(r.Key)]; !ok || m.GetResult() != res {
			t.Errorf("outcome of %s: %s", r.Key, m.GetResult())
		}
		delete(want, string(r.Key))
	}

	key := contracts.KeywordID("zain-iraq", "ar", "#زين_الجديد")
	var o analysisv1.KeywordOverride
	for _, r := range consume(t, ctx, e.brokers, e.cfg.Kafka.TopicPrefix+topics.AnalysisKeywordOverrides, 1) {
		decode(t, r, &o)
	}
	if err := conformance.KeywordOverride(&o, conformance.Options{Production: true}); err != nil {
		t.Fatalf("override: %v", err)
	}
	if o.GetKind() != analysisv1.KeywordOverrideKind_KEYWORD_OVERRIDE_KIND_PIN || o.GetKeywordId() != key ||
		o.GetSetByActionId() != add.GetActionId() || o.GetNote() != "launch" {
		t.Errorf("override: %v", &o)
	}
	var d analysisv1.DiscoveredKeyword
	var r *kgo.Record
	for _, rec := range consume(t, ctx, e.brokers, e.cfg.Kafka.TopicPrefix+topics.AnalysisDiscoveredKeywords, 1) {
		r = rec
	}
	decode(t, r, &d)
	if err := conformance.DiscoveredKeyword(&d, conformance.Options{Production: true}); err != nil {
		t.Fatalf("term: %v", err)
	}
	if string(r.Key) != key || !d.GetPinned() || d.GetSource() != analysisv1.DiscoverySource_DISCOVERY_SOURCE_PINNED {
		t.Errorf("term %s: %v", r.Key, &d)
	}
}
