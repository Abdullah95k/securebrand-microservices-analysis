package ingest

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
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

type fakeNameSets struct {
	sets []store.NameSet
	fail error
}

func (f *fakeNameSets) StoreNameSet(_ context.Context, set store.NameSet) (store.NameSetResult, error) {
	if f.fail != nil {
		return store.NameSetResult{}, f.fail
	}
	f.sets = append(f.sets, set)
	return store.NameSetResult{Outcome: store.NameSetStored, Names: len(set.Names)}, nil
}

// TestTrackedNamesHandle: of a batch only the newest good record is stored;
// one that fails the contract or has no value is passed over; a failing
// store fails the batch, to be tried again, and counts nothing. No name is
// logged.
func TestTrackedNamesHandle(t *testing.T) {
	var logs bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	rec := func(event string, sec int64, names ...string) *kgo.Record {
		m := &portalv1.TrackedNames{EventId: event, SentAt: timestamppb.New(time.Unix(sec, 0))}
		for _, n := range names {
			m.Names = append(m.Names, &portalv1.TrackedName{Text: n})
		}
		b, err := proto.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return &kgo.Record{Key: []byte("all"), Value: b}
	}
	counts := func() (n [3]float64) {
		for i, o := range []string{store.NameSetStored, store.NameSetOlder, "invalid"} {
			n[i] = testutil.ToFloat64(ametrics.NamesRecords.WithLabelValues(o))
		}
		return n
	}
	batch := []*kgo.Record{rec("e1", 10, "korek"), rec("e3", 30, "korek", "zain"), rec("bad", 40, "zain", "korek"),
		rec("e2", 20, "asiacell"), {Key: []byte("all")}}
	f := &fakeNameSets{fail: errors.New("down")}
	c := &TrackedNames{st: f}
	start := counts()
	if err := c.Handle(context.Background(), batch); err == nil || counts() != start {
		t.Fatalf("a failing store: %v %v", err, counts())
	}
	f.fail = nil
	if err := c.Handle(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	if len(f.sets) != 1 || f.sets[0].EventID != "e3" || !slices.Equal(f.sets[0].Names, []string{"korek", "zain"}) ||
		!f.sets[0].SentAt.Equal(time.Unix(30, 0)) {
		t.Fatalf("%+v", f.sets)
	}
	if got := counts(); got != [3]float64{start[0] + 1, start[1] + 2, start[2] + 2} {
		t.Errorf("%v from %v", got, start)
	}
	if err := c.Handle(context.Background(), []*kgo.Record{{Key: []byte("all")}}); err != nil || len(f.sets) != 1 {
		t.Fatalf("only a record with no value: %v %v", err, f.sets)
	}
	for _, n := range []string{"korek", "zain", "asiacell"} {
		if strings.Contains(logs.String(), n) {
			t.Errorf("a name in the logs:\n%s", logs.String())
		}
	}
	if !strings.Contains(logs.String(), "event_id=e3") {
		t.Errorf("logs:\n%s", logs.String())
	}
}
