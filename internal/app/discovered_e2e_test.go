package app_test

import (
	"context"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	contracts "github.com/abdullah95k/securebrand-contracts"
	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/discover"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// TestDiscoveredKeywordEndToEnd runs the relay against real Postgres and
// Redpanda (REQ-027 PR 3): a term a person pins goes out on
// analysis.discovered_keywords.v1 keyed by its keyword ID, passing the
// contract's conformance checks, and blocking it puts a last, already
// expired record and then a tombstone there.
func TestDiscoveredKeywordEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	started := time.Now().Unix() / 60
	e := newE2E(t, ctx, []string{"content"})
	a := e.app
	if _, err := a.Store.SyncKeywords(ctx, []store.Keyword{{ID: "zain-iraq:ar:زين", Keyword: "زين", Group: "zain-iraq", Language: "ar"}}); err != nil {
		t.Fatal(err)
	}
	d := e.cfg.Analysis.Keywords.Discover
	life := store.Lifecycle{ExpireAfter: d.ExpireAfter, Publish: d.Publish}
	key := contracts.KeywordID("zain-iraq", "ar", "#زين_الجديد")
	pin := store.Override{Group: "zain-iraq", Term: discover.HashtagKey("#زين_الجديد"), Spelling: "#زين_الجديد", Kind: "hashtag",
		Action: "pin", By: "e2e", Language: "ar", Script: "arabic", KeywordID: key}
	if _, err := a.Store.AddKeywordOverride(ctx, pin); err != nil {
		t.Fatal(err)
	}
	if st, err := a.Store.SettleDiscovered(ctx, time.Now(), life); err != nil || st.Activated != 1 || st.Published != 1 {
		t.Fatalf("pin: %+v (%v)", st, err)
	}

	stop := e.run(t, ctx, "relay")
	defer stop()
	topic := e.cfg.Kafka.TopicPrefix + topics.AnalysisDiscoveredKeywords
	cl, err := kgo.NewClient(kgo.SeedBrokers(e.brokers...), kgo.ConsumeTopics(topic), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	next := func() *kgo.Record {
		t.Helper()
		for ctx.Err() == nil {
			var r *kgo.Record
			cl.PollRecords(ctx, 1).EachRecord(func(rec *kgo.Record) { r = rec })
			if r != nil {
				return r
			}
		}
		t.Fatal("timed out")
		return nil
	}

	r := next()
	if string(r.Key) != key || r.Value == nil {
		t.Fatalf("first record: key %q, value %d bytes", r.Key, len(r.Value))
	}
	var m analysisv1.DiscoveredKeyword
	if err := proto.Unmarshal(r.Value, &m); err != nil {
		t.Fatal(err)
	}
	if err := conformance.DiscoveredKeyword(&m, conformance.Options{Production: true}); err != nil {
		t.Fatalf("conformance: %v", err)
	}
	if !m.GetPinned() || m.GetSource() != analysisv1.DiscoverySource_DISCOVERY_SOURCE_PINNED || int64(m.GetVersion()) < started ||
		m.GetSpelling() != "#زين_الجديد" || m.GetGroup() != "zain-iraq" {
		t.Errorf("record: %v", &m)
	}
	var typ string
	for _, h := range r.Headers {
		if h.Key == "sb-type" {
			typ = string(h.Value)
		}
	}
	if typ != string(proto.MessageName(&m)) {
		t.Errorf("sb-type %q", typ)
	}

	// Blocked: withdrawn.
	if _, err := a.Store.AddKeywordOverride(ctx, store.Override{Term: pin.Term, Spelling: pin.Spelling, Kind: "hashtag", Action: "block",
		By: "e2e"}); err != nil {
		t.Fatal(err)
	}
	if st, err := a.Store.SettleDiscovered(ctx, time.Now(), life); err != nil || st.Deactivated != 1 || st.Withdrawn != 1 {
		t.Fatalf("block: %+v (%v)", st, err)
	}
	r = next()
	if string(r.Key) != key || r.Value == nil {
		t.Fatalf("after the block: key %q, value %d bytes, want the last record", r.Key, len(r.Value))
	}
	var last analysisv1.DiscoveredKeyword
	if err := proto.Unmarshal(r.Value, &last); err != nil {
		t.Fatal(err)
	}
	if err := conformance.DiscoveredKeyword(&last, conformance.Options{Production: true}); err != nil {
		t.Fatalf("last record's conformance: %v", err)
	}
	// Still pinned in its group, but blocked everywhere: not pinned, and
	// already expired; a hashtag, since PINNED needs the pin to hold.
	if last.GetPinned() || last.GetSource() != analysisv1.DiscoverySource_DISCOVERY_SOURCE_HASHTAG || last.GetVersion() <= m.GetVersion() ||
		!last.GetExpiresAt().AsTime().Equal(last.GetDecidedAt().AsTime()) || last.GetExpiresAt().AsTime().After(time.Now()) {
		t.Errorf("last record: %v", &last)
	}
	if r := next(); string(r.Key) != key || r.Value != nil {
		t.Fatalf("after the last record: key %q, value %d bytes, want a tombstone", r.Key, len(r.Value))
	}

	// The pin and the block, on analysis.keyword_overrides.v1 (contracts
	// v1.10.0); the block, set without a language, takes its term's.
	kinds := map[analysisv1.KeywordOverrideKind]*analysisv1.KeywordOverride{}
	for _, r := range consume(t, ctx, e.brokers, e.cfg.Kafka.TopicPrefix+topics.AnalysisKeywordOverrides, 2) {
		var o analysisv1.KeywordOverride
		decode(t, r, &o)
		if err := conformance.KeywordOverride(&o, conformance.Options{Production: true}); err != nil {
			t.Errorf("override %s: %v", r.Key, err)
		}
		kinds[o.GetKind()] = &o
	}
	if p := kinds[analysisv1.KeywordOverrideKind_KEYWORD_OVERRIDE_KIND_PIN]; p == nil || p.GetKeywordId() != key || int64(p.GetVersion()) < started {
		t.Errorf("pin override: %v", p)
	}
	if b := kinds[analysisv1.KeywordOverrideKind_KEYWORD_OVERRIDE_KIND_BLOCK]; b == nil || b.GetGroup() != "" || b.GetLanguage() != "ar" {
		t.Errorf("block override: %v", b)
	}
}
