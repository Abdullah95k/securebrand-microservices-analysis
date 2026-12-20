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

// FaceActionApplier applies a batch of the portal's face actions in order
// (faceactions.Applier); an error has the batch tried again.
type FaceActionApplier interface {
	ApplyFaceActions(ctx context.Context, actions []*portalv1.FaceAction) error
}

// FaceActions reads portal.face_actions.v1 (contracts v1.9.0, REQ-028 F5),
// what a person does on faces in the portal or the staff console, in its
// own consumer group, from the start: an action already kept or refused
// changes nothing again, so after a restore every action is applied once
// more, in order. Offsets are committed only once a batch is applied. A
// record that fails the contract is counted and passed over. Logs carry
// action IDs and counts only.
type FaceActions struct {
	cl    *kgo.Client
	apply FaceActionApplier
}

// FaceActionsConfig configures the portal.face_actions.v1 consumer.
type FaceActionsConfig struct {
	Kafka kafka.ClientConfig
	Group string // analysis.faces.actions.consumer_group
	Apply FaceActionApplier
}

// NewFaceActions creates the consumer.
func NewFaceActions(cfg FaceActionsConfig) (*FaceActions, error) {
	if cfg.Group == "" {
		return nil, errors.New("face actions: no consumer group (analysis.faces.actions.consumer_group)")
	}
	cl, err := kgo.NewClient(append(cfg.Kafka.Opts(),
		kgo.ConsumerGroup(cfg.Kafka.TopicPrefix+cfg.Group),
		kgo.ConsumeTopics(cfg.Kafka.TopicPrefix+topics.PortalFaceActions),
		kgo.DisableAutoCommit(),
		kgo.BlockRebalanceOnPoll(),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.FetchMaxWait(time.Second),
	)...)
	if err != nil {
		return nil, fmt.Errorf("face actions: %w", err)
	}
	return &FaceActions{cl: cl, apply: cfg.Apply}, nil
}

// Run consumes until ctx ends.
func (c *FaceActions) Run(ctx context.Context) error {
	return runBatches(ctx, c.cl, "face actions", c.Handle)
}

// Handle decodes a batch and applies its valid actions, in order.
func (c *FaceActions) Handle(ctx context.Context, recs []*kgo.Record) error {
	var actions []*portalv1.FaceAction
	for _, r := range recs {
		m, id, err := adapter.DecodeFaceAction(r.Value)
		if err != nil {
			ametrics.FaceActions.WithLabelValues("invalid", "invalid").Inc()
			slog.Warn("face actions: record passed over", "action_id", id, "offset", r.Offset, "partition", r.Partition, "err", err)
			continue
		}
		if m != nil {
			actions = append(actions, m)
		}
	}
	if len(actions) == 0 {
		return nil
	}
	return c.apply.ApplyFaceActions(ctx, actions)
}
