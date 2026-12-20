// Package embed turns analysed posts and comments into vectors (D-086, the
// owner, 20 Dec 2026) with a local model on the cluster's CPUs: Hugging
// Face's text-embeddings-inference serving BAAI/bge-m3, which reads Arabic,
// Iraqi dialect and Kurdish. No outside vendor and no bill: the server runs
// in the cluster (the chart's embed component). The vectors go to
// analysis.embeddings (pgvector), for similar items and, later, for finding
// items near a topic or entity.
package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/run"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// Embedder turns texts into vectors, one per text, in order.
type Embedder interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// Client calls a text-embeddings-inference server's /embed endpoint, with
// normalised vectors (cosine distance) and texts cut to the model's limit.
type Client struct {
	URL  string
	HTTP *http.Client
}

// Embed asks for the vectors of texts.
func (c *Client) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	body, err := json.Marshal(map[string]any{"inputs": texts, "normalize": true, "truncate": true})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.URL, "/")+"/embed", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	if err != nil {
		return nil, fmt.Errorf("embed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("embed: status %d: %s", resp.StatusCode, strings.TrimSpace(string(b[:min(len(b), 300)])))
	}
	var out [][]float32
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("embed: answer: %w", err)
	}
	if len(out) != len(texts) {
		return nil, fmt.Errorf("embed: %d vectors for %d texts", len(out), len(texts))
	}
	return out, nil
}

// Worker embeds queued items: it claims a batch, sends their texts, and
// stores the vectors. A failed request puts the batch back for a minute.
type Worker struct {
	Store    *store.Store
	Embedder Embedder
	Cfg      config.AnalysisEmbed
}

// Run works until ctx ends. While the queue is empty it polls less and
// less often, up to IdlePoll.
func (w *Worker) Run(ctx context.Context) error {
	idle := &run.Idle{Min: w.Cfg.Poll, Max: w.Cfg.IdlePoll}
	if idle.Min <= 0 {
		idle.Min = time.Second
	}
	for ctx.Err() == nil {
		n, err := w.Once(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Warn("analysis: embed", "err", err)
		}
		if n > 0 && err == nil {
			idle.Busy()
			continue
		}
		idle.Wait(ctx)
	}
	return nil
}

// errDims: the server's vectors aren't the configured length.
var errDims = errors.New("embed: the server's vectors have the wrong length")

// Once embeds one batch; it returns how many items it took off the queue.
func (w *Worker) Once(ctx context.Context) (int, error) {
	jobs, err := w.Store.ClaimEmbeds(ctx, max(w.Cfg.Batch, 1), w.Cfg.Lease)
	if err != nil || len(jobs) == 0 {
		return 0, err
	}
	var empty []string
	var todo []store.EmbedJob
	var texts []string
	for _, j := range jobs {
		t := strings.TrimSpace(j.Text)
		if t == "" {
			empty = append(empty, j.ContentID)
			continue
		}
		todo = append(todo, j)
		texts = append(texts, cut(t, w.Cfg.MaxChars))
	}
	if err := w.Store.DropEmbeds(context.WithoutCancel(ctx), empty); err != nil {
		return 0, err
	}
	ametrics.Embedded.WithLabelValues("empty").Add(float64(len(empty)))
	if len(todo) == 0 {
		return len(empty), nil
	}
	start := time.Now()
	rctx, cancel := context.WithTimeout(ctx, w.Cfg.Timeout)
	vecs, err := w.Embedder.Embed(rctx, texts)
	cancel()
	if err == nil {
		for _, v := range vecs {
			if len(v) != w.Cfg.Dims {
				err = fmt.Errorf("%w: %d values, want %d (analysis.embed.dims)", errDims, len(v), w.Cfg.Dims)
				break
			}
		}
	}
	if err != nil {
		ametrics.Embedded.WithLabelValues("failed").Add(float64(len(todo)))
		ids := make([]string, len(todo))
		for i, j := range todo {
			ids[i] = j.ContentID
		}
		if rerr := w.Store.ReleaseEmbeds(context.WithoutCancel(ctx), ids, time.Minute); rerr != nil {
			slog.Error("analysis: embed batch not released", "err", rerr)
		}
		return len(empty), err
	}
	ametrics.EmbedSecs.WithLabelValues().Observe(time.Since(start).Seconds())
	es := make([]store.Embedding, len(todo))
	for i, j := range todo {
		es[i] = store.Embedding{Job: j, Model: w.Cfg.Model, Vector: vecs[i]}
	}
	if err := w.Store.WriteEmbeddings(context.WithoutCancel(ctx), es); err != nil {
		return len(empty), err
	}
	ametrics.Embedded.WithLabelValues("embedded").Add(float64(len(es)))
	return len(jobs), nil
}

// cut shortens a text to at most n bytes, on a character boundary (the
// server also truncates to the model's token limit).
func cut(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}
