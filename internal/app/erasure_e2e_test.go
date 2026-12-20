package app_test

import (
	"context"
	"strings"
	"testing"
	"time"

	lifecyclev1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/lifecycle/v1"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// TestPersonalErasureEndToEnd: the ingest role reads lifecycle.erasure.v1
// in its own consumer group. In apply mode an account's request records
// its suppression entry and is done, without keeping the subject's ID; a
// person's is applied; a record that isn't a personal-data erasure is
// passed over.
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
	stop := e.run(t, ctx, "ingest")
	defer stop()
	waitFor(t, ctx, func() bool {
		return count(t, a, `SELECT count(*) FROM analysis.erasures WHERE request_id IN ('r1', 'r3') AND done_at IS NOT NULL`) == 2
	})
	if n := count(t, a, `SELECT count(*) FROM analysis.erasures WHERE request_id = 'r1' AND subject = 'account' AND subject_key IS NULL
		AND replacement_id = 'tt:account:erased:x1' AND subject_hash IS NOT NULL`); n != 1 {
		t.Fatal("the account's request kept its ID or lost its replacement")
	}
	if n := count(t, a, `SELECT count(*) FROM analysis.erasure_suppressions WHERE replacement_id = 'tt:account:erased:x1'`); n != 1 {
		t.Fatal("no suppression entry")
	}
	if n := count(t, a, `SELECT count(*) FROM analysis.erasures WHERE request_id = 'r2'`); n != 0 {
		t.Fatal("a record without scope or replacement was kept")
	}
}
