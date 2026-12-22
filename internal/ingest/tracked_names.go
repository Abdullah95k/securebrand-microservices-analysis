package ingest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	portalv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/portal/v1"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/adapter"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/kafka"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// NameSetStore keeps the names the portal's organisations follow
// (store.Store).
type NameSetStore interface {
	StoreNameSet(ctx context.Context, set store.NameSet) (store.NameSetResult, error)
}

// TrackedNames reads portal.tracked_names.v1 (contracts v1.16.0, owner
// D-112), one list over all organisations, in its own consumer group, from
// the start. A good record replaces the set held; one that fails the
// contract, has no value or isn't newer is passed over. Offsets are
// committed only once a batch is stored. Logs carry the record's event ID
// and counts, never a name.
type TrackedNames struct {
	cl *kgo.Client
	st NameSetStore
}

// NewTrackedNames creates the consumer (group:
// analysis.tracked_names.consumer_group).
func NewTrackedNames(kc kafka.ClientConfig, group string, st NameSetStore) (*TrackedNames, error) {
	if group == "" {
		return nil, errors.New("tracked names: no consumer group (analysis.tracked_names.consumer_group)")
	}
	cl, err := kgo.NewClient(append(kc.Opts(),
		kgo.ConsumerGroup(kc.TopicPrefix+group),
		kgo.ConsumeTopics(kc.TopicPrefix+topics.PortalTrackedNames),
		kgo.DisableAutoCommit(),
		kgo.BlockRebalanceOnPoll(),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.FetchMaxWait(time.Second),
	)...)
	if err != nil {
		return nil, fmt.Errorf("tracked names: %w", err)
	}
	return &TrackedNames{cl: cl, st: st}, nil
}

// Run consumes until ctx ends.
func (c *TrackedNames) Run(ctx context.Context) error {
	return runBatchesBehind(ctx, c.cl, "tracked names", c.Handle, func(n int64) { ametrics.NamesBehind.Set(float64(n)) })
}

// Handle stores the newest good record of a batch: going through the older
// ones too would drop a name and list it again, with its counts lost.
func (c *TrackedNames) Handle(ctx context.Context, recs []*kgo.Record) error {
	var newest *portalv1.TrackedNames
	var older, invalid int
	for _, r := range recs {
		m, err := adapter.DecodeTrackedNames(r.Key, r.Value)
		switch {
		case err != nil:
			invalid++
			slog.Warn("tracked names: record passed over", "offset", r.Offset)
		case newest == nil:
			newest = m
		case m.GetSentAt().AsTime().After(newest.GetSentAt().AsTime()):
			newest = m
			older++
		default:
			older++
		}
	}
	if newest != nil {
		set := store.NameSet{EventID: newest.GetEventId(), SentAt: newest.GetSentAt().AsTime()}
		for _, n := range newest.GetNames() {
			set.Names = append(set.Names, n.GetText())
		}
		res, err := c.st.StoreNameSet(ctx, set)
		if err != nil {
			return err
		}
		ametrics.NamesRecords.WithLabelValues(res.Outcome).Inc()
		slog.Info("tracked names: record", "event_id", set.EventID, "outcome", res.Outcome, "names", res.Names,
			"before", res.Before, "added", res.Added, "lost", res.Lost)
	}
	// Counted once the batch is stored: a batch tried again counts once.
	ametrics.NamesRecords.WithLabelValues("invalid").Add(float64(invalid))
	ametrics.NamesRecords.WithLabelValues(store.NameSetOlder).Add(float64(older))
	return nil
}
