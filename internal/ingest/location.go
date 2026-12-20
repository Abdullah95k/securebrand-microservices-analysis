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
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/location"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/kafka"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// LocationRecords reads the accounts' own records (content.account.v1) for
// what they state about where they are (owner D-101), in its own consumer
// group, from the topic's start, so every account already recorded is
// read once. Storing is idempotent (the latest version wins). Offsets are
// committed once a batch is stored. A record that can't be read is counted
// and passed over; logs carry counts and positions only (a record holds
// personal data).
type LocationRecords struct {
	cl    *kgo.Client
	lists *location.Lists
	store *store.Store
}

// LocationRecordsConfig configures the consumer.
type LocationRecordsConfig struct {
	Kafka kafka.ClientConfig
	Group string // analysis.location.consumer_group
	Lists *location.Lists
	Store *store.Store
}

// NewLocationRecords creates the consumer.
func NewLocationRecords(cfg LocationRecordsConfig) (*LocationRecords, error) {
	if cfg.Group == "" {
		return nil, errors.New("location: no consumer group (analysis.location.consumer_group)")
	}
	cl, err := kgo.NewClient(append(cfg.Kafka.Opts(),
		kgo.ConsumerGroup(cfg.Kafka.TopicPrefix+cfg.Group),
		kgo.ConsumeTopics(cfg.Kafka.TopicPrefix+topics.ContentAccount),
		kgo.DisableAutoCommit(),
		kgo.BlockRebalanceOnPoll(),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.FetchMaxWait(time.Second),
	)...)
	if err != nil {
		return nil, fmt.Errorf("location: %w", err)
	}
	return &LocationRecords{cl: cl, lists: cfg.Lists, store: cfg.Store}, nil
}

// Run consumes until ctx ends.
func (c *LocationRecords) Run(ctx context.Context) error {
	return runBatches(ctx, c.cl, "location records", c.Handle)
}

// Handle reads a batch of records and stores what they state.
func (c *LocationRecords) Handle(ctx context.Context, recs []*kgo.Record) error {
	var out []core.LocationRecord
	for _, r := range recs {
		if len(r.Value) == 0 {
			continue // a tombstone: the account's erasure removes its rows
		}
		lr, err := adapter.DecodeLocationRecord(r.Value, c.lists)
		if err != nil {
			ametrics.LocationRecords.WithLabelValues("undecodable").Inc()
			slog.Warn("location: record passed over", "partition", r.Partition, "offset", r.Offset, "err", err)
			continue
		}
		out = append(out, *lr)
	}
	if len(out) == 0 {
		return nil
	}
	n, err := c.store.UpsertLocationRecords(ctx, out)
	if err != nil {
		return err
	}
	ametrics.LocationRecords.WithLabelValues("read").Add(float64(len(out)))
	ametrics.LocationRecords.WithLabelValues("stored").Add(float64(n))
	return nil
}
