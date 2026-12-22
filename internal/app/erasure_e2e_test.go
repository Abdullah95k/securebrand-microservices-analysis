package app_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"
	lifecyclev1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/lifecycle/v1"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// TestPersonalErasureEndToEnd: the ingest role reads lifecycle.erasure.v1
// in its own consumer group. In apply mode an account's request records
// its suppression entry and is done, without keeping the subject's ID; a
// person's is applied; a record that isn't a personal-data erasure is
// refused. Each is answered on lifecycle.erasure_outcomes.v1. A record
// without a value on content.media.v1, read in a group of its own, is noted
// as withdrawn; one with a value isn't.
func TestPersonalErasureEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	e := newE2E(t, ctx, []string{"content"})
	a := e.app
	a.Store.ErasureMode = config.ErasureApply
	a.Store.ErasureKey = []byte(strings.Repeat("k", 32))
	pf := fakePlatform{t: t, prod: e.prod}
	at := timestamppb.New(time.Now().Add(-time.Minute))
	pf.send(ctx, topics.LifecycleErasure, "tt:account:1", &lifecyclev1.Erasure{EventId: "e1", RequestId: "r1", Platform: "tt",
		SubjectType: lifecyclev1.SubjectType_SUBJECT_TYPE_ACCOUNT, SubjectId: "tt:account:1", OwnerOrderRef: "D-098/1", RequestedAt: at,
		Scope: lifecyclev1.ErasureScope_ERASURE_SCOPE_PERSONAL_DATA, ReplacementId: "tt:account:erased:x1"})
	pf.send(ctx, topics.LifecycleErasure, "tt:account:2", &lifecyclev1.Erasure{EventId: "e2", RequestId: "r2", Platform: "tt",
		SubjectType: lifecyclev1.SubjectType_SUBJECT_TYPE_ACCOUNT, SubjectId: "tt:account:2", OwnerOrderRef: "D-098/2", RequestedAt: at})
	pf.send(ctx, topics.LifecycleErasure, "person:7", &lifecyclev1.Erasure{EventId: "e3", RequestId: "r3",
		SubjectType: lifecyclev1.SubjectType_SUBJECT_TYPE_PERSON, SubjectId: "person:7", OwnerOrderRef: "D-098/3", RequestedAt: at,
		Scope: lifecyclev1.ErasureScope_ERASURE_SCOPE_PERSONAL_DATA})
	pf.send(ctx, topics.ContentMedia, "tt:media:kept", &contentv1.Media{Envelope: envelope("media", "tt:media:kept", "kept", time.Now(), 1)})
	if err := e.prod.ProduceSync(ctx, &kgo.Record{Topic: e.prod.Topic(topics.ContentMedia), Key: []byte("tt:media:gone")}); err != nil {
		t.Fatal(err)
	}
	stop := e.run(t, ctx, "ingest", "relay")
	defer stop()
	waitFor(t, ctx, func() bool {
		return count(t, a, `SELECT count(*) FROM analysis.erasures WHERE request_id IN ('r1', 'r3') AND done_at IS NOT NULL
			OR request_id = 'r2'`) == 3 &&
			count(t, a, `SELECT count(*) FROM analysis.withdrawn_media WHERE media_id = 'tt:media:gone' AND applied_at IS NOT NULL`) == 1
	})
	if n := count(t, a, `SELECT count(*) FROM analysis.withdrawn_media`); n != 1 {
		t.Errorf("%d files withdrawn, want 1", n)
	}
	if n := count(t, a, `SELECT count(*) FROM analysis.erasures WHERE request_id = 'r1' AND subject = 'account' AND subject_key IS NULL
		AND replacement_id = 'tt:account:erased:x1' AND subject_hash IS NOT NULL`); n != 1 {
		t.Fatal("the account's request kept its ID or lost its replacement")
	}
	if n := count(t, a, `SELECT count(*) FROM analysis.erasure_suppressions WHERE replacement_id = 'tt:account:erased:x1'`); n != 1 {
		t.Fatal("no suppression entry")
	}
	if n := count(t, a, `SELECT count(*) FROM analysis.erasures WHERE request_id = 'r2' AND refusal = 'invalid' AND subject_key IS NULL
		AND done_at IS NULL`); n != 1 {
		t.Fatal("a record without scope or replacement wasn't refused, or keeps its subject")
	}
	if n := count(t, a, `SELECT count(*) FROM analysis.erasure_suppressions`); n != 1 {
		t.Fatal("a refused record was applied")
	}
	// The job answers within a minute; here at once.
	if _, err := a.Store.AnswerErasures(ctx, 100); err != nil {
		t.Fatal(err)
	}
	want := map[string]lifecyclev1.ErasureResult{"r1:analysis": lifecyclev1.ErasureResult_ERASURE_RESULT_NOTHING_HELD,
		"r2:analysis": lifecyclev1.ErasureResult_ERASURE_RESULT_REFUSED, "r3:analysis": lifecyclev1.ErasureResult_ERASURE_RESULT_NOTHING_HELD}
	got := consume(t, ctx, e.brokers, e.cfg.Kafka.TopicPrefix+topics.LifecycleErasureOutcomes, len(want))
	for key, result := range want {
		var m lifecyclev1.ErasureOutcome
		if got[key] == nil || proto.Unmarshal(got[key].Value, &m) != nil {
			t.Fatalf("no answer %s", key)
		}
		if err := conformance.ErasureOutcome(&m, conformance.Options{Production: true}); err != nil || m.GetResult() != result {
			t.Errorf("%s: %v, want %s (%v)", key, &m, result, err)
		}
	}
}
