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
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// KeywordActionApplier applies a batch of the portal's keyword actions in
// order (discover.Actions); an error has the batch tried again.
type KeywordActionApplier interface {
	ApplyKeywordActions(ctx context.Context, actions []*portalv1.KeywordAction) error
	// RefuseRecord answers a record that fails the contract but names a
	// well-formed action ID: refused as invalid (contracts v1.17.0).
	RefuseRecord(ctx context.Context, actionID string) error
}

// KeywordActions reads portal.keyword_actions.v1 (contracts v1.10.0), what
// a person does on the portal's keywords page, in its own consumer group,
// from the start: the topic is kept for good, and an action already kept
// changes nothing again, so after a restore every action is applied once
// more, in order. Offsets are committed only once a batch is applied. A
// record that fails the contract is counted and passed over. Logs carry
// action IDs and counts only.
type KeywordActions struct {
	cl    *kgo.Client
	apply KeywordActionApplier
}

// KeywordActionsConfig configures the portal.keyword_actions.v1 consumer.
type KeywordActionsConfig struct {
	Kafka kafka.ClientConfig
	Group string // analysis.keywords.discover.actions.consumer_group
	Apply KeywordActionApplier
}

// NewKeywordActions creates the consumer.
func NewKeywordActions(cfg KeywordActionsConfig) (*KeywordActions, error) {
	if cfg.Group == "" {
		return nil, errors.New("keyword actions: no consumer group (analysis.keywords.discover.actions.consumer_group)")
	}
	cl, err := kgo.NewClient(append(cfg.Kafka.Opts(),
		kgo.ConsumerGroup(cfg.Kafka.TopicPrefix+cfg.Group),
		kgo.ConsumeTopics(cfg.Kafka.TopicPrefix+topics.PortalKeywordActions),
		kgo.DisableAutoCommit(),
		kgo.BlockRebalanceOnPoll(),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.FetchMaxWait(time.Second),
	)...)
	if err != nil {
		return nil, fmt.Errorf("keyword actions: %w", err)
	}
	return &KeywordActions{cl: cl, apply: cfg.Apply}, nil
}

// Run consumes until ctx ends.
func (c *KeywordActions) Run(ctx context.Context) error {
	return runBatches(ctx, c.cl, "keyword actions", c.Handle)
}

// Handle decodes a batch and applies its valid actions, in order.
func (c *KeywordActions) Handle(ctx context.Context, recs []*kgo.Record) error {
	var actions []*portalv1.KeywordAction
	for _, r := range recs {
		m, id, err := adapter.DecodeKeywordAction(r.Value)
		if err != nil {
			if id != "" {
				if err := c.apply.RefuseRecord(ctx, id); err != nil {
					return err
				}
			}
			ametrics.KeywordActions.WithLabelValues("invalid", "invalid").Inc()
			slog.Warn("keyword actions: record passed over", "action_id", id, "offset", r.Offset, "partition", r.Partition, "err", err)
			continue
		}
		if m != nil {
			actions = append(actions, m)
		}
	}
	if len(actions) == 0 {
		return nil
	}
	return c.apply.ApplyKeywordActions(ctx, actions)
}
