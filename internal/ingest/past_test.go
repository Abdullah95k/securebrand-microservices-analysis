package ingest

import (
	"context"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/adapter"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/kafka"
)

// The past readings' hook reaches the consumer that calls it.
func TestNewKeepsPast(t *testing.T) {
	called := 0
	c, err := New(Config{Kafka: kafka.ClientConfig{Brokers: []string{"localhost:1"}}, Group: "g", Decoder: adapter.Decoder{Content: true},
		Past: func(context.Context, []string) error { called++; return nil }})
	if err != nil {
		t.Fatal(err)
	}
	if c.past == nil || c.past(context.Background(), nil) != nil || called != 1 {
		t.Error("New dropped Past")
	}
}
