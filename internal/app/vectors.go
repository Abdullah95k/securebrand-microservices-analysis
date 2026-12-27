package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/embed"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/kafka"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/relay"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/vectors"
)

// producer gives the process's Kafka producer.
func (a *App) producer() (*kafka.Producer, error) {
	if a.Producer == nil {
		p, err := kafka.NewProducer(a.Kafka)
		if err != nil {
			return nil, err
		}
		a.Producer = p
	}
	return a.Producer, nil
}

// vectorsRole runs the job that makes a vector for every text in the platform's
// ClickHouse (analysis.vectors).
func (a *App) vectorsRole() (func(context.Context) error, error) {
	cfg := a.Cfg.Analysis
	vc, pc := cfg.Vectors, cfg.Providers[cfg.Vectors.Provider]
	prod, err := a.producer()
	if err != nil {
		return nil, err
	}
	hc := &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true,
		MaxIdleConns: vc.AtOnce, MaxIdleConnsPerHost: vc.AtOnce, IdleConnTimeout: 90 * time.Second, TLSHandshakeTimeout: 10 * time.Second}}
	job := &vectors.Job{Store: a.Store, Cfg: vc, Price: provider.Pricing(cfg.Pricing).Price(vc.Model).Input, Now: time.Now,
		Open: openTexts,
		Embed: func(ctx context.Context, dims int, texts []string) ([][]float32, int, error) {
			return (&embed.OpenAI{BaseURL: pc.BaseURL, APIKey: pc.APIKey, Model: vc.Model, Dims: dims, HTTP: hc, Bytes: true}).Embed(ctx, texts)
		},
		Outbound: func(text string) string {
			if cfg.Privacy.MaskTaggedUsers {
				text = vectors.Handles.ReplaceAllString(text, textnorm.TagPlaceholder)
			}
			return a.Pipeline.Outbound(text, nil, 0)
		},
		Publish: publishVectors(prod),
	}
	return func(ctx context.Context) error {
		if pc.APIKey == "" {
			slog.Error("analysis: no vectors, the provider has no key; the role waits for a restart",
				"provider", vc.Provider, "env", "SB_ANALYSIS_ANALYSIS__PROVIDERS__"+strings.ToUpper(vc.Provider)+"__API_KEY")
			<-ctx.Done()
			return nil
		}
		return Every(ctx, "vectors", time.Minute, job.Run)
	}, nil
}

// openTexts connects to the platform's ClickHouse with the login of the job
// that makes the vectors.
func openTexts(ctx context.Context) (vectors.Archive, error) {
	c, err := archive.ConfigFromEnv(os.Getenv)
	if err != nil {
		return nil, err
	}
	c.Limits = archive.VectorLimits
	db, err := archive.Open(ctx, c, "sb-analysis-vectors")
	if err != nil {
		return nil, err
	}
	return db, nil
}

// publishVectors hands vectors over to Kafka, and waits until they are there.
func publishVectors(prod *kafka.Producer) func(context.Context, []vectors.Vector) error {
	return func(ctx context.Context, vs []vectors.Vector) error {
		recs := make([]*kgo.Record, len(vs))
		for i, v := range vs {
			key, m := v.Event()
			b, err := proto.Marshal(m)
			if err != nil {
				return err
			}
			recs[i] = &kgo.Record{Topic: prod.Topic(topics.AnalysisTextVectors), Key: []byte(key), Value: b, Headers: relay.Headers(string(proto.MessageName(m)))}
		}
		var failed error
		n := 0
		for _, err := range prod.ProduceEach(ctx, recs...) {
			if err != nil {
				n++
				failed = err
			}
		}
		ametrics.Published.WithLabelValues(topics.AnalysisTextVectors).Add(float64(len(vs) - n))
		if failed != nil {
			ametrics.PublishFailed.WithLabelValues(topics.AnalysisTextVectors).Add(float64(n))
			return errors.Join(fmt.Errorf("%d of %d records", n, len(vs)), failed)
		}
		return nil
	}
}
