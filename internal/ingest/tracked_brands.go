package ingest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/adapter"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/kafka"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// BrandStore ties the portal's brands to entities and answers them
// (store.Store).
type BrandStore interface {
	ApplyBrand(ctx context.Context, b store.Brand) (string, error)
	RefuseBrandRecord(ctx context.Context, ref, eventID string) error
	ForgetBrand(ctx context.Context, ref string) error
}

// TrackedBrands reads portal.tracked_brands.v1 (contracts v1.17.0) in its
// own consumer group, from the start: a record is a brand as it is now, a
// tombstone ends it. Offsets are committed only once a batch is stored.
// Logs carry the brand's random reference and the record's event ID, never
// a name nor the entity's ID.
type TrackedBrands struct {
	cl *kgo.Client
	st BrandStore
	// changed is called after a batch that changed the registry.
	changed func(context.Context) error
}

// NewTrackedBrands creates the consumer (group:
// analysis.tracked_brands.consumer_group).
func NewTrackedBrands(kc kafka.ClientConfig, group string, st BrandStore, changed func(context.Context) error) (*TrackedBrands, error) {
	if group == "" {
		return nil, errors.New("tracked brands: no consumer group (analysis.tracked_brands.consumer_group)")
	}
	cl, err := kgo.NewClient(append(kc.Opts(),
		kgo.ConsumerGroup(kc.TopicPrefix+group),
		kgo.ConsumeTopics(kc.TopicPrefix+topics.PortalTrackedBrands),
		kgo.DisableAutoCommit(),
		kgo.BlockRebalanceOnPoll(),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.FetchMaxWait(time.Second),
	)...)
	if err != nil {
		return nil, fmt.Errorf("tracked brands: %w", err)
	}
	return &TrackedBrands{cl: cl, st: st, changed: changed}, nil
}

// Run consumes until ctx ends.
func (c *TrackedBrands) Run(ctx context.Context) error {
	return runBatchesBehind(ctx, c.cl, "tracked brands", c.Handle, func(n int64) { ametrics.BrandsBehind.Set(float64(n)) })
}

// Handle applies a batch in order. A batch tried again changes nothing
// twice.
func (c *TrackedBrands) Handle(ctx context.Context, recs []*kgo.Record) error {
	changed := false
	for _, r := range recs {
		ref, event, outcome, err := c.one(ctx, r)
		if err != nil {
			return err
		}
		ametrics.BrandsRecords.WithLabelValues(outcome).Inc()
		switch outcome {
		case "unanswered":
			slog.Warn("tracked brands: record passed over, unanswered", "offset", r.Offset)
			continue
		case store.BrandInvalid:
			slog.Warn("tracked brands: record fails the contract", "brand_ref", ref, "event_id", event, "offset", r.Offset)
			continue
		case store.BrandRepeated, store.BrandOlder:
		default:
			changed = true
		}
		slog.Info("tracked brands: record", "brand_ref", ref, "event_id", event, "outcome", outcome)
	}
	if changed && c.changed != nil {
		// This process reads with the new names at once, the others within
		// a minute.
		if err := c.changed(ctx); err != nil {
			slog.Warn("tracked brands: the registry is read again within a minute", "err", err)
		}
	}
	return nil
}

func (c *TrackedBrands) one(ctx context.Context, r *kgo.Record) (ref, event, outcome string, err error) {
	if r.Value == nil {
		if ref = adapter.BrandRef(r.Key); ref == "" {
			return "", "", "unanswered", nil
		}
		return ref, "", store.BrandForgotten, c.st.ForgetBrand(ctx, ref)
	}
	m, ref, event, bad := adapter.DecodeTrackedBrand(r.Key, r.Value)
	switch {
	case bad != nil && (ref == "" || event == ""):
		return "", "", "unanswered", nil
	case bad != nil:
		return ref, event, store.BrandInvalid, c.st.RefuseBrandRecord(ctx, ref, event)
	}
	outcome, err = c.st.ApplyBrand(ctx, store.Brand{Ref: ref, EventID: event, SentAt: m.GetSentAt().AsTime(), Type: m.GetType(),
		Name: m.GetName(), NameEN: m.GetNameEn(), Spellings: m.GetSpellings()})
	return ref, event, outcome, err
}
