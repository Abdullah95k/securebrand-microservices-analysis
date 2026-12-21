package ingest

import (
	"context"
	"errors"
	"testing"
	"time"

	portalv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/portal/v1"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// fakeClientSources records what Handle asks of the store.
type fakeClientSources struct {
	stored   []store.ClientSet
	rejected []string // client/event
	applies  []bool
	fail     error
}

func (f *fakeClientSources) StoreClientSet(_ context.Context, set store.ClientSet, apply bool) (store.ClientSetResult, error) {
	if f.fail != nil {
		return store.ClientSetResult{}, f.fail
	}
	f.stored = append(f.stored, set)
	f.applies = append(f.applies, apply)
	return store.ClientSetResult{Outcome: store.ClientSetStored, Accounts: len(set.Accounts)}, nil
}

func (f *fakeClientSources) RejectClientSet(_ context.Context, client, event string, apply bool) error {
	if f.fail != nil {
		return f.fail
	}
	f.rejected = append(f.rejected, client+"/"+event)
	f.applies = append(f.applies, apply)
	return nil
}

func (f *fakeClientSources) SyncPortalSources(context.Context, bool) (bool, int, error) {
	return false, 0, f.fail
}

const (
	csClientA = "00000000-0000-4000-8000-0000000000aa"
	csClientB = "00000000-0000-4000-8000-0000000000bb"
)

func csRecord(t *testing.T, offset int64, client, event string, edit func(*portalv1.ClientSources)) *kgo.Record {
	t.Helper()
	m := &portalv1.ClientSources{EventId: event, ClientId: client, SentAt: timestamppb.New(time.Unix(1700000000, 0)),
		Accounts: []*portalv1.SourceAccount{
			{AccountId: "fb:account:100000000000001", Role: portalv1.SourceRole_SOURCE_ROLE_OWN},
			{AccountId: "tt:account:222", Role: portalv1.SourceRole_SOURCE_ROLE_WATCHED},
		}}
	if edit != nil {
		edit(m)
	}
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return &kgo.Record{Key: []byte(client), Value: b, Offset: offset}
}

// TestClientSourcesHandle: of an organisation's good records in a batch
// only the last is stored; a record failing the contract is passed over
// and answered (RejectClientSet) without touching the set; one with no
// readable organisation or event is passed over unanswered; the apply
// switch goes to the store as set.
func TestClientSourcesHandle(t *testing.T) {
	invalid := testutil.ToFloat64(ametrics.ClientSources.WithLabelValues("invalid"))
	unanswered := testutil.ToFloat64(ametrics.ClientSources.WithLabelValues("unanswered"))
	f := &fakeClientSources{}
	c := &ClientSources{st: f, apply: true}
	recs := []*kgo.Record{
		csRecord(t, 1, csClientA, "a1", nil),
		csRecord(t, 2, csClientB, "b1", func(m *portalv1.ClientSources) { m.Accounts = nil; m.Closed = true }),
		csRecord(t, 3, csClientA, "a2", func(m *portalv1.ClientSources) { m.Accounts = m.Accounts[:1] }),
		// Out of order: fails the contract, answered.
		csRecord(t, 4, csClientB, "b2", func(m *portalv1.ClientSources) { m.Accounts[0], m.Accounts[1] = m.Accounts[1], m.Accounts[0] }),
		// Not a record: unanswered.
		{Key: []byte(csClientA), Value: []byte{0xff, 0xff}, Offset: 5},
	}
	if err := c.Handle(context.Background(), recs); err != nil {
		t.Fatal(err)
	}
	if len(f.stored) != 2 || f.stored[0].ClientID != csClientB || f.stored[1].EventID != "a2" {
		t.Fatalf("stored %+v", f.stored)
	}
	b, a := f.stored[0], f.stored[1]
	if !b.Closed || len(b.Accounts) != 0 || !b.SentAt.Equal(time.Unix(1700000000, 0)) {
		t.Fatalf("closed set %+v", b)
	}
	if len(a.Accounts) != 1 || a.Accounts[0] != (store.PortalAccount{ID: "fb:account:100000000000001", Role: store.PortalOwn}) {
		t.Fatalf("set %+v", a)
	}
	if len(f.rejected) != 1 || f.rejected[0] != csClientB+"/b2" {
		t.Fatalf("rejected %v", f.rejected)
	}
	for _, apply := range f.applies {
		if !apply {
			t.Fatal("apply switch not passed")
		}
	}
	if d := testutil.ToFloat64(ametrics.ClientSources.WithLabelValues("invalid")) - invalid; d != 1 {
		t.Fatalf("invalid counted %v", d)
	}
	if d := testutil.ToFloat64(ametrics.ClientSources.WithLabelValues("unanswered")) - unanswered; d != 1 {
		t.Fatalf("unanswered counted %v", d)
	}
	// Roles: anything but OWN is watched.
	set := clientSet(&portalv1.ClientSources{ClientId: csClientA, Accounts: []*portalv1.SourceAccount{{AccountId: "tt:account:1"}}})
	if set.Accounts[0].Role != store.PortalWatched || !set.SentAt.IsZero() {
		t.Fatalf("unset role %+v", set)
	}
	// A store failure stops the batch so its offsets aren't committed.
	f = &fakeClientSources{fail: errors.New("down")}
	c = &ClientSources{st: f}
	if err := c.Handle(context.Background(), recs[:1]); err == nil {
		t.Fatal("store failure not returned")
	}
	if err := c.Handle(context.Background(), recs[3:4]); err == nil {
		t.Fatal("reject failure not returned")
	}
}

// TestWaiting: records not yet stored count from their first offset; once
// stored, from the one after their last; partitions without a high
// watermark count nothing.
func TestWaiting(t *testing.T) {
	recs := []*kgo.Record{{Partition: 0, Offset: 4}, {Partition: 0, Offset: 6}, {Partition: 1, Offset: 0}}
	hwm := map[int32]int64{0: 10, 1: 1}
	if n := waiting(hwm, recs, false); n != 6+1 {
		t.Fatalf("before %d", n)
	}
	if n := waiting(hwm, recs, true); n != 3 {
		t.Fatalf("after %d", n)
	}
	if n := waiting(map[int32]int64{}, recs, false); n != 0 {
		t.Fatalf("no watermark %d", n)
	}
	if n := waiting(hwm, nil, true); n != 0 {
		t.Fatalf("no records %d", n)
	}
}
