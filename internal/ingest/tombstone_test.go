package ingest

import (
	"context"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/adapter"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// A record with no value withdraws its key (fbs, for an erased account and
// for a post read again under its real ID): it is skipped and counted, not
// an undecodable record, and nothing is stored or deleted for it.
func TestFlushSkipsTombstones(t *testing.T) {
	c := &Consumer{prefix: "p.", dec: adapter.Decoder{Content: true}}
	in := []string{topics.ContentPost, topics.ContentComment, topics.ContentMetrics, topics.ContentAccount}
	var recs []*kgo.Record
	before := map[string][2]float64{}
	for _, topic := range in {
		before[topic] = [2]float64{testutil.ToFloat64(ametrics.Tombstones.WithLabelValues(topic)),
			testutil.ToFloat64(ametrics.Undecodable.WithLabelValues(topic))}
		recs = append(recs, &kgo.Record{Topic: "p." + topic, Key: []byte("fb:post:777")})
	}
	// The consumer has no store: a write would panic.
	if err := c.Flush(context.Background(), recs); err != nil {
		t.Fatal(err)
	}
	for _, topic := range in {
		if n := testutil.ToFloat64(ametrics.Tombstones.WithLabelValues(topic)) - before[topic][0]; n != 1 {
			t.Errorf("%s: %v tombstones counted, want 1", topic, n)
		}
		if n := testutil.ToFloat64(ametrics.Undecodable.WithLabelValues(topic)) - before[topic][1]; n != 0 {
			t.Errorf("%s: %v undecodable, want none", topic, n)
		}
	}
}
