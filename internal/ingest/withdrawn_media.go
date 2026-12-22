package ingest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/kafka"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// WithdrawnMedia reads content.media.v1, in its own consumer group, for the
// records without a value only: a collector withdraws a file's record that
// way when it erases the person the file is about. tks does it for the cover
// of an erased person's sound, whose maker it may never have named here.
// Every other record is skipped unread. Media IDs are never logged, only
// counts.
type WithdrawnMedia struct {
	cl       *kgo.Client
	store    *store.Store
	consumer string
}

// WithdrawnMediaConfig configures the content.media.v1 consumer.
type WithdrawnMediaConfig struct {
	Kafka    kafka.ClientConfig
	Group    string // analysis.erasure.withdrawn_group
	Store    *store.Store
	Consumer string // the media acknowledgements' consumer name
}

// NewWithdrawnMedia creates the consumer.
func NewWithdrawnMedia(cfg WithdrawnMediaConfig) (*WithdrawnMedia, error) {
	if cfg.Group == "" {
		return nil, errors.New("withdrawn media: no consumer group (analysis.erasure.withdrawn_group)")
	}
	cl, err := kgo.NewClient(append(cfg.Kafka.Opts(),
		kgo.ConsumerGroup(cfg.Kafka.TopicPrefix+cfg.Group),
		kgo.ConsumeTopics(cfg.Kafka.TopicPrefix+topics.ContentMedia),
		kgo.DisableAutoCommit(),
		kgo.BlockRebalanceOnPoll(),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.FetchMaxWait(time.Second),
	)...)
	if err != nil {
		return nil, fmt.Errorf("withdrawn media: %w", err)
	}
	return &WithdrawnMedia{cl: cl, store: cfg.Store, consumer: cfg.Consumer}, nil
}

// Run consumes until ctx ends.
func (c *WithdrawnMedia) Run(ctx context.Context) error {
	return runBatches(ctx, c.cl, "withdrawn media", c.Handle)
}

// Handle handles a batch of records; a store failure stops it, to be
// retried.
func (c *WithdrawnMedia) Handle(ctx context.Context, recs []*kgo.Record) error {
	var ids []string
	for _, r := range recs {
		// An empty value is a message with no field set, not a withdrawal.
		if r.Value != nil {
			continue
		}
		if !mediaKey(r.Key) {
			ametrics.WithdrawnMedia.WithLabelValues("invalid").Inc()
			slog.Warn("withdrawn media: record passed over: its key isn't a media ID", "offset", r.Offset, "partition", r.Partition)
			continue
		}
		ids = append(ids, string(r.Key))
	}
	if len(ids) == 0 {
		return nil
	}
	noted, erased, err := c.store.WithdrawMedia(ctx, ids, c.consumer)
	if err != nil {
		return err
	}
	ametrics.WithdrawnMedia.WithLabelValues("noted").Add(float64(noted))
	ametrics.WithdrawnMedia.WithLabelValues("erased").Add(float64(erased))
	slog.Info("analysis: media withdrawn by its collector", "records", len(ids), "new", noted, "sound_covers_erased", erased)
	return nil
}

// mediaKey reports whether a record's key is a media ID
// (<platform>:media:<the collector's ID>).
func mediaKey(key []byte) bool {
	platform, rest, _ := strings.Cut(string(key), ":")
	id, ok := strings.CutPrefix(rest, "media:")
	return platform != "" && ok && id != "" && len(key) <= 256
}
