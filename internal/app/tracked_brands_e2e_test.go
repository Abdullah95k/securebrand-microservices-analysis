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

	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	portalv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/portal/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// TestTrackedBrandsEndToEnd: with analysis.tracked_brands on, the ingest
// role reads portal.tracked_brands.v1 in its own consumer group. A brand
// gets an entity and its answer on analysis.tracked_brand_entities.v1, the
// registry this process reads with has it at once, and a tombstone is
// answered with one.
func TestTrackedBrandsEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	e := newE2E(t, ctx, []string{"content"})
	e.cfg.Analysis.Brands.Enabled = true
	e.cfg.Analysis.Brands.ConsumerGroup = fmt.Sprintf("analysis-tracked-brands-%d", rand.Int64N(1<<30))
	pf := fakePlatform{t: t, prod: e.prod}
	at := timestamppb.New(time.Now().Add(-time.Minute))
	stays, goes := uuid.NewString(), uuid.NewString()
	pf.send(ctx, topics.PortalTrackedBrands, goes, &portalv1.TrackedBrand{EventId: "e2", BrandRef: goes, SentAt: at, Type: "brand", Name: "Warda"})
	if err := e.prod.ProduceSync(ctx, &kgo.Record{Topic: e.cfg.Kafka.TopicPrefix + topics.PortalTrackedBrands, Key: []byte(goes)}); err != nil {
		t.Fatal(err)
	}
	// Last, so once it is there, so is what came before.
	pf.send(ctx, topics.PortalTrackedBrands, stays, &portalv1.TrackedBrand{EventId: "e1", BrandRef: stays, SentAt: at, Type: "brand",
		Name: "مطعم الريف", NameEn: "Al Reef", Spellings: []string{"alreef"}})
	stop := e.run(t, ctx, "ingest", "relay")
	defer stop()
	waitFor(t, ctx, func() bool {
		return count(t, e.app, `SELECT count(*) FROM analysis.tracked_brands`) == 1 &&
			count(t, e.app, `SELECT count(*) FROM analysis.outbox`) == 0 && e.app.Pipeline.Entities().Link("", "alreef") == "al-reef"
	})
	last := map[string]*analysisv1.TrackedBrandEntity{}
	for _, r := range consume(t, ctx, e.brokers, e.cfg.Kafka.TopicPrefix+topics.AnalysisTrackedBrandEntities, 2) {
		if r.Value == nil {
			last[string(r.Key)] = nil
			continue
		}
		var m analysisv1.TrackedBrandEntity
		decode(t, r, &m)
		if err := conformance.TrackedBrandEntity(&m, conformance.Options{Production: true}); err != nil {
			t.Fatalf("answer: %v", err)
		}
		last[string(r.Key)] = &m
	}
	if m := last[stays]; m.GetEntityId() != "al-reef" || m.GetBrandEventId() != "e1" {
		t.Errorf("answer: %s", m.GetState())
	}
	if m, ok := last[goes]; !ok || m != nil {
		t.Error("the tombstone isn't answered with one")
	}
}
