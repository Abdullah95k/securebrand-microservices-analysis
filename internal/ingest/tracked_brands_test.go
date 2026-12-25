package ingest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	portalv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/portal/v1"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

type fakeBrands struct {
	did  []string
	fail error
}

func (f *fakeBrands) ApplyBrand(_ context.Context, b store.Brand) (string, error) {
	f.did = append(f.did, fmt.Sprintf("apply %s %s %s/%s %d", b.EventID, b.Type, b.Name, b.NameEN, len(b.Spellings)))
	return store.BrandLinked, f.fail
}

func (f *fakeBrands) RefuseBrandRecord(_ context.Context, _, eventID string) error {
	f.did = append(f.did, "refuse "+eventID)
	return f.fail
}

func (f *fakeBrands) ForgetBrand(context.Context, string) error {
	f.did = append(f.did, "forget")
	return f.fail
}

// TestTrackedBrandsHandle: a batch is applied in order; a record that names
// no brand or event is passed over; a failing store fails the batch; the
// registry is read again only when something changed. No name is logged.
func TestTrackedBrandsHandle(t *testing.T) {
	var logs bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	ref := uuid.NewString()
	rec := func(key, event, brandRef, name string) *kgo.Record {
		b, err := proto.Marshal(&portalv1.TrackedBrand{EventId: event, BrandRef: brandRef, SentAt: timestamppb.New(time.Unix(1_790_000_000, 0)),
			Type: "brand", Name: name, NameEn: "Secret Sweets", Spellings: []string{"secretsweets"}})
		if err != nil {
			t.Fatal(err)
		}
		return &kgo.Record{Key: []byte(key), Value: b}
	}
	f := &fakeBrands{}
	refreshed := 0
	c := &TrackedBrands{st: f, changed: func(context.Context) error { refreshed++; return nil }}
	passed := []*kgo.Record{
		rec(ref, "e2", ref, " spaced "),               // fails the contract
		rec(uuid.NewString(), "e3", ref, "حلويات سر"), // another brand's key
		rec("all", "e4", "all", "حلويات سر"),          // no reference
		rec(ref, "", ref, "حلويات سر"),                // no event
		{Key: []byte(ref), Value: []byte("\xff")},     // no record
		{Key: []byte(strings.ToUpper(ref))},           // no reference
	}
	unanswered := testutil.ToFloat64(ametrics.BrandsRecords.WithLabelValues("unanswered"))
	if err := c.Handle(context.Background(), passed); err != nil || refreshed != 0 {
		t.Fatalf("records passed over: %v, registry read %d times", err, refreshed)
	}
	if n := testutil.ToFloat64(ametrics.BrandsRecords.WithLabelValues("unanswered")) - unanswered; n != 5 {
		t.Errorf("%v unanswered, want 5", n)
	}
	if err := c.Handle(context.Background(), []*kgo.Record{rec(ref, "e1", ref, "حلويات سر"), {Key: []byte(ref)}}); err != nil || refreshed != 1 {
		t.Fatalf("%v, registry read %d times", err, refreshed)
	}
	if want := []string{"refuse e2", "apply e1 brand حلويات سر/Secret Sweets 1", "forget"}; !slices.Equal(f.did, want) {
		t.Errorf("did %q, want %q", f.did, want)
	}
	f.fail = errors.New("down")
	if err := c.Handle(context.Background(), []*kgo.Record{{Key: []byte(ref)}}); err == nil {
		t.Error("a failing store didn't fail the batch")
	}
	for _, word := range []string{"سر", "Secret", "secretsweets", "spaced"} {
		if strings.Contains(logs.String(), word) {
			t.Errorf("the log holds a name (%q)", word)
		}
	}
}
