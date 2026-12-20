package app_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"
	discoveryv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/discovery/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// TestCandidateScoreEndToEnd runs ingest (with analysis.candidates.enabled)
// and relay against real Postgres and Redpanda: a fake platform publishes
// an account's profile and a discovery candidate for it, and the score
// comes out on analysis.candidate_score.v1 keyed as the candidate, passing
// the contract's conformance checks, read with the bio.
func TestCandidateScoreEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	e := newE2E(t, ctx, []string{"content"})
	e.cfg.Analysis.Candidates.Enabled = true
	e.cfg.Analysis.Candidates.Every = 200 * time.Millisecond
	a := e.app
	pf := fakePlatform{t: t, prod: e.prod}
	if _, err := a.DB.Exec(ctx, `INSERT INTO analysis.clients (client_id, name) VALUES ('c1', 'Client')`); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.TrackEntity(ctx, "c1", "asiacell", "own"); err != nil {
		t.Fatal(err)
	}
	if err := a.RefreshEntities(ctx); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	pf.send(ctx, topics.ContentAccount, "fb:account:42", &contentv1.Account{
		Envelope: envelope("account", "fb:account:42", "42", now, now.UnixMicro()), Type: contentv1.AccountType_ACCOUNT_TYPE_PAGE,
		Handle: "agent.page", DisplayName: "Agent Page", Bio: &contentv1.Text{Text: "وكيل آسياسيل في البصرة", PlatformLanguage: "ar"}})
	const key = "fb|fb:account:42"
	pf.send(ctx, topics.DiscoveryCandidate, key, &discoveryv1.Candidate{EventId: "evt-cand-42", TargetPlatform: "fb",
		Account: &contentv1.AccountRef{Id: "fb:account:42", Platform: "fb"}, FoundAt: timestamppb.New(now), FoundBy: "igdisc",
		SourcePlatform: "ig", Source: discoveryv1.Source_SOURCE_PROFILE_LINK, Outcome: discoveryv1.Outcome_OUTCOME_PENDING})

	stop := e.run(t, ctx, "ingest", "relay")
	defer stop()

	got := consume(t, ctx, e.brokers, e.cfg.Kafka.TopicPrefix+topics.AnalysisCandidateScore, 1)
	r, ok := got[key]
	if !ok {
		t.Fatalf("no score keyed %q: %v", key, got)
	}
	var sc analysisv1.CandidateScore
	if err := proto.Unmarshal(r.Value, &sc); err != nil {
		t.Fatal(err)
	}
	if err := conformance.CandidateScore(&sc, conformance.Options{Production: true}); err != nil {
		t.Fatalf("conformance: %v", err)
	}
	var typ string
	for _, h := range r.Headers {
		if h.Key == "sb-type" {
			typ = string(h.Value)
		}
	}
	if typ != string(proto.MessageName(&sc)) {
		t.Errorf("sb-type %q", typ)
	}
	if sc.GetCandidateEventId() != "evt-cand-42" || !slices.Contains(sc.GetInputs(), "bio") ||
		!slices.Equal(sc.GetMatchedEntityIds(), []string{"asiacell"}) || !slices.Contains(sc.GetRelevance().GetMatchedRules(), "place-basra") {
		t.Errorf("score: candidate event %q, inputs %v, entities %v, rules %v", sc.GetCandidateEventId(), sc.GetInputs(),
			sc.GetMatchedEntityIds(), sc.GetRelevance().GetMatchedRules())
	}
	if a := sc.GetAccount(); a.GetHandle() != "agent.page" || a.GetDisplayName() != "Agent Page" {
		t.Errorf("account %v: names from the profile", a)
	}
}
