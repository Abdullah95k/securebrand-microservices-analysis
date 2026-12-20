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

// Erasures reads lifecycle.erasure.v1 (contracts v1.8.0, the owner's
// D-098), a person's request to have their personal data deleted, in its
// own consumer group, from the start: the topic is compacted and kept for
// good, so after a restore every request is applied again. Each request is
// handled as analysis.erasure.mode says (store.ErasePersonal). Offsets are
// committed only once a batch is handled. Logs carry request IDs and
// counts, never a subject's ID.
type Erasures struct {
	cl       *kgo.Client
	store    *store.Store
	consumer string
}

// ErasuresConfig configures the lifecycle.erasure.v1 consumer.
type ErasuresConfig struct {
	Kafka    kafka.ClientConfig
	Group    string // analysis.erasure.consumer_group
	Store    *store.Store
	Consumer string // the media acknowledgements' consumer name
}

// NewErasures creates the consumer.
func NewErasures(cfg ErasuresConfig) (*Erasures, error) {
	if cfg.Group == "" {
		return nil, errors.New("erasures: no consumer group (analysis.erasure.consumer_group)")
	}
	cl, err := kgo.NewClient(append(cfg.Kafka.Opts(),
		kgo.ConsumerGroup(cfg.Kafka.TopicPrefix+cfg.Group),
		kgo.ConsumeTopics(cfg.Kafka.TopicPrefix+topics.LifecycleErasure),
		kgo.DisableAutoCommit(),
		kgo.BlockRebalanceOnPoll(),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.FetchMaxWait(time.Second),
	)...)
	if err != nil {
		return nil, fmt.Errorf("erasures: %w", err)
	}
	return &Erasures{cl: cl, store: cfg.Store, consumer: cfg.Consumer}, nil
}

// Run consumes until ctx ends.
func (c *Erasures) Run(ctx context.Context) error {
	defer c.cl.Close()
	for {
		f := c.cl.PollRecords(ctx, 100)
		if ctx.Err() != nil {
			c.cl.AllowRebalance()
			return nil
		}
		f.EachError(func(t string, p int32, err error) {
			if !errors.Is(err, context.Canceled) {
				slog.Warn("erasures: fetch error", "topic", t, "partition", p, "err", err)
			}
		})
		recs := f.Records()
		if len(recs) == 0 {
			c.cl.AllowRebalance()
			continue
		}
		for {
			err := c.Handle(ctx, recs)
			if err == nil {
				break
			}
			if ctx.Err() != nil {
				c.cl.AllowRebalance()
				return nil
			}
			// Never commit past a request not handled: retry the batch.
			slog.Error("erasures: batch failed; retrying", "records", len(recs), "err", err)
			select {
			case <-ctx.Done():
				c.cl.AllowRebalance()
				return nil
			case <-time.After(5 * time.Second):
			}
		}
		if err := c.cl.CommitRecords(ctx, recs...); err != nil {
			slog.Warn("erasures: commit failed", "err", err)
		}
		c.cl.AllowRebalance()
	}
}

// Handle handles a batch of records in order. A record that isn't a valid
// personal-data erasure is counted and passed over; a store failure stops
// the batch, to be retried.
func (c *Erasures) Handle(ctx context.Context, recs []*kgo.Record) error {
	for _, r := range recs {
		e, err := adapter.DecodeLifecycleErasure(r.Value)
		if err != nil {
			ametrics.Erasures.WithLabelValues("invalid").Inc()
			slog.Warn("erasures: record passed over", "offset", r.Offset, "partition", r.Partition, "err", err)
			continue
		}
		if e == nil {
			continue // a tombstone: compaction's, nothing to undo
		}
		stats, err := c.store.ErasePersonal(ctx, *e, c.consumer)
		if err != nil {
			return fmt.Errorf("erasure %s: %w", e.RequestID, err)
		}
		ametrics.Erasures.WithLabelValues(e.Subject).Inc()
		slog.Info("analysis: personal-data erasure", "request", e.RequestID, "subject", e.Subject, "stats", stats)
	}
	return nil
}
