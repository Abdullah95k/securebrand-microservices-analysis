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

// ClientSourcesStore keeps the portal's organisation sets (store.Store).
type ClientSourcesStore interface {
	StoreClientSet(ctx context.Context, set store.ClientSet, apply bool) (store.ClientSetResult, error)
	RejectClientSet(ctx context.Context, clientID, eventID string, apply bool) error
	SyncPortalSources(ctx context.Context, apply bool) (bool, int, error)
}

// ClientSources reads portal.client_sources.v1 (contracts v1.13.0, owner
// D-102), each portal organisation's whole current set of pages, in its own
// consumer group, from the start. Each record is stored in one transaction
// (and applied in it while analysis.client_sources.apply is on), then
// answered on analysis.client_sources_applied.v1; offsets are committed
// only once a batch is stored. A record that fails the contract is passed
// over, never a stop: the organisation's last good set stays, and the
// acknowledgement names the record. Logs carry organisation IDs, event IDs
// and counts only: never an account.
type ClientSources struct {
	cl    *kgo.Client
	st    ClientSourcesStore
	apply bool
}

// ClientSourcesConfig configures the portal.client_sources.v1 consumer.
type ClientSourcesConfig struct {
	Kafka kafka.ClientConfig
	Group string // analysis.client_sources.consumer_group
	Store ClientSourcesStore
	Apply bool // analysis.client_sources.apply
}

// NewClientSources creates the consumer.
func NewClientSources(cfg ClientSourcesConfig) (*ClientSources, error) {
	if cfg.Group == "" {
		return nil, errors.New("client sources: no consumer group (analysis.client_sources.consumer_group)")
	}
	cl, err := kgo.NewClient(append(cfg.Kafka.Opts(),
		kgo.ConsumerGroup(cfg.Kafka.TopicPrefix+cfg.Group),
		kgo.ConsumeTopics(cfg.Kafka.TopicPrefix+topics.PortalClientSources),
		kgo.DisableAutoCommit(),
		kgo.BlockRebalanceOnPoll(),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.FetchMaxWait(time.Second),
	)...)
	if err != nil {
		return nil, fmt.Errorf("client sources: %w", err)
	}
	return &ClientSources{cl: cl, st: cfg.Store, apply: cfg.Apply}, nil
}

// Run brings client_sources in line with the apply switch when it turned
// since the last start, then consumes until ctx ends.
func (c *ClientSources) Run(ctx context.Context) error {
	for {
		turned, n, err := c.st.SyncPortalSources(ctx, c.apply)
		if err == nil {
			if turned {
				ametrics.ClientSourcesSync.WithLabelValues().Inc()
				slog.Info("client sources: apply switch synced", "apply", c.apply, "organisations", n)
			}
			break
		}
		slog.Error("client sources: apply switch sync failed; retrying", "err", err)
		select {
		case <-ctx.Done():
			c.cl.Close()
			return nil
		case <-time.After(5 * time.Second):
		}
	}
	return runBatchesBehind(ctx, c.cl, "client sources", c.Handle, func(n int64) {
		ametrics.ClientSourcesBehind.Set(float64(n))
	})
}

// clientRecord is one record of a batch, decoded.
type clientRecord struct {
	set           store.ClientSet
	client, event string
	ok            bool
	offset        int64
}

// Handle stores a batch's records in order. Of an organisation's records
// that passed the contract, only its last in the batch is stored (it
// replaces the set anyway), so a batch tried again never puts an older set
// back for a moment.
func (c *ClientSources) Handle(ctx context.Context, recs []*kgo.Record) error {
	decoded := make([]clientRecord, 0, len(recs))
	last := map[string]int{}
	for _, r := range recs {
		m, client, event, err := adapter.DecodeClientSources(r.Key, r.Value)
		d := clientRecord{client: client, event: event, ok: err == nil, offset: r.Offset}
		if d.ok {
			d.set = clientSet(m)
			last[client] = len(decoded)
		}
		decoded = append(decoded, d)
	}
	for i, d := range decoded {
		switch {
		case d.ok && last[d.client] != i:
			continue
		case d.ok:
			res, err := c.st.StoreClientSet(ctx, d.set, c.apply)
			if err != nil {
				return err
			}
			ametrics.ClientSources.WithLabelValues(res.Outcome).Inc()
			slog.Info("client sources: record", "client_id", d.client, "event_id", d.event, "outcome", res.Outcome,
				"accounts", res.Accounts, "left_out", res.LeftOut, "added", res.Added, "removed", res.Removed)
		case d.client == "" || d.event == "":
			ametrics.ClientSources.WithLabelValues("unanswered").Inc()
			slog.Warn("client sources: record passed over, unanswered", "offset", d.offset)
		default:
			if err := c.st.RejectClientSet(ctx, d.client, d.event, c.apply); err != nil {
				return err
			}
			ametrics.ClientSources.WithLabelValues("invalid").Inc()
			slog.Warn("client sources: record passed over", "client_id", d.client, "event_id", d.event, "offset", d.offset)
		}
	}
	return nil
}

// clientSet maps a record that passed the contract.
func clientSet(m *portalv1.ClientSources) store.ClientSet {
	set := store.ClientSet{ClientID: m.GetClientId(), EventID: m.GetEventId(), Closed: m.GetClosed()}
	if t := m.GetSentAt(); t != nil {
		set.SentAt = t.AsTime()
	}
	for _, a := range m.GetAccounts() {
		role := store.PortalWatched
		if a.GetRole() == portalv1.SourceRole_SOURCE_ROLE_OWN {
			role = store.PortalOwn
		}
		set.Accounts = append(set.Accounts, store.PortalAccount{ID: a.GetAccountId(), Role: role})
	}
	return set
}
