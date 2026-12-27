// Package embed turns analysed posts and comments into vectors (D-086, the
// owner, 20 Dec 2026). Either with a local model on the cluster's CPUs:
// Hugging Face's text-embeddings-inference serving BAAI/bge-m3, which reads
// Arabic, Iraqi dialect and Kurdish, with no outside vendor and no bill
// (the chart's embed component); or, since D-094 (the owner, 20 Dec 2026),
// with OpenAI's embeddings API, on its own budget line. The vectors go to
// analysis.embeddings (pgvector), for similar items and, later, for finding
// items near a topic or entity.
package embed

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/run"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// Embedder turns texts into vectors, one per text, in order, and says how
// many tokens it was billed for (0 for the own server).
type Embedder interface {
	Embed(ctx context.Context, texts []string) ([][]float32, int, error)
}

// Client calls a text-embeddings-inference server's /embed endpoint, with
// normalised vectors (cosine distance) and texts cut to the model's limit.
type Client struct {
	URL  string
	HTTP *http.Client
	// Queries: the texts are searches, for which some models want other words
	// in front than for texts that are kept.
	Queries bool
}

// Embed asks for the vectors of texts.
func (c *Client) Embed(ctx context.Context, texts []string) ([][]float32, int, error) {
	vecs, err := c.embed(ctx, texts)
	return vecs, 0, err
}

func (c *Client) embed(ctx context.Context, texts []string) ([][]float32, error) {
	// Our own server then answers with bytes; text-embeddings-inference
	// doesn't know the field and answers with numbers.
	in := map[string]any{"inputs": texts, "normalize": true, "truncate": true, "encoding_format": "base64"}
	if c.Queries {
		in["prompt_name"] = "query"
	}
	body, err := json.Marshal(in)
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
	var got []vector
	if err := json.Unmarshal(b, &got); err != nil {
		return nil, fmt.Errorf("embed: answer: %w", err)
	}
	if len(got) != len(texts) {
		return nil, fmt.Errorf("embed: %d vectors for %d texts", len(got), len(texts))
	}
	out := make([][]float32, len(got))
	for i, v := range got {
		out[i] = v
	}
	return out, nil
}

// vector is a list of numbers, or their 32-bit form, little-endian, in base64.
type vector []float32

func (v *vector) UnmarshalJSON(b []byte) error {
	if len(b) == 0 || b[0] != '"' {
		return json.Unmarshal(b, (*[]float32)(v))
	}
	var raw []byte
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	if len(raw)%4 != 0 {
		return fmt.Errorf("a vector of %d bytes", len(raw))
	}
	*v = make(vector, len(raw)/4)
	for i := range *v {
		(*v)[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[4*i:]))
	}
	return nil
}

// OpenAI calls an OpenAI-compatible /embeddings endpoint (owner D-094:
// OpenAI's text-embedding-3-large), asking for Dims values a vector. Its
// vectors come normalised (cosine distance). The key goes in the
// Authorization header only and is never logged.
type OpenAI struct {
	BaseURL string
	APIKey  string
	Model   string
	Dims    int
	HTTP    *http.Client
	// Prefix goes in front of every text: the instruction some models want
	// before a search, and not before a text that is kept.
	Prefix string
	// Bytes asks for the values as bytes, a third to a quarter of the size.
	Bytes bool
}

// Embed asks for the vectors of texts; it returns the tokens billed.
func (c *OpenAI) Embed(ctx context.Context, texts []string) ([][]float32, int, error) {
	in := map[string]any{"model": c.Model, "input": texts, "encoding_format": "float"}
	if c.Bytes {
		in["encoding_format"] = "base64"
	}
	if c.Prefix != "" {
		with := make([]string, len(texts))
		for i, t := range texts {
			with[i] = c.Prefix + t
		}
		in["input"] = with
	}
	if c.Dims > 0 {
		in["dimensions"] = c.Dims
	}
	body, err := json.Marshal(in)
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.BaseURL, "/")+"/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("embed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	if err != nil {
		return nil, 0, fmt.Errorf("embed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, 0, &StatusError{Status: resp.StatusCode, Code: errorCode(b)}
	}
	var out struct {
		Data []struct {
			Index     int    `json:"index"`
			Embedding vector `json:"embedding"`
		} `json:"data"`
		Usage struct {
			PromptTokens int `json:"prompt_tokens"`
			TotalTokens  int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, 0, fmt.Errorf("embed: answer: %w", err)
	}
	vecs := make([][]float32, len(texts))
	for _, d := range out.Data {
		if d.Index < 0 || d.Index >= len(texts) || vecs[d.Index] != nil {
			return nil, 0, fmt.Errorf("embed: answer: index %d of %d texts", d.Index, len(texts))
		}
		vecs[d.Index] = d.Embedding
	}
	for i, v := range vecs {
		if v == nil {
			return nil, 0, fmt.Errorf("embed: no vector for text %d of %d", i+1, len(texts))
		}
	}
	return vecs, max(out.Usage.TotalTokens, out.Usage.PromptTokens), nil
}

// StatusError is an outside API's answer other than 200. It keeps the status
// and a code from errorCodes, and nothing else of the answer: an API may
// repeat the texts it was sent, and an error is logged.
type StatusError struct {
	Status int
	Code   string
}

func (e *StatusError) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("embed: status %d", e.Status)
	}
	return fmt.Sprintf("embed: status %d (%s)", e.Status, e.Code)
}

// errorCodes are the codes and types let through from an error's answer:
// OpenAI's, and those of a request that FastAPI refuses.
var errorCodes = map[string]bool{
	"insufficient_quota": true, "billing_hard_limit_reached": true, "rate_limit_exceeded": true, "requests": true, "tokens": true,
	"invalid_api_key": true, "authentication_error": true, "permission_error": true, "model_not_found": true,
	"invalid_request_error": true, "context_length_exceeded": true, "string_above_max_length": true, "array_above_max_length": true,
	"server_error": true, "engine_overloaded": true, "missing": true, "value_error": true, "string_too_long": true, "too_long": true,
	"literal_error": true, "extra_forbidden": true, "json_invalid": true,
}

// errorCode finds a known code in an error's answer, "" for none.
func errorCode(body []byte) string {
	// Each on its own, and what doesn't fit is left out: the answers of
	// different APIs have different shapes.
	var e struct{ Error struct{ Code, Type any } }
	_ = json.Unmarshal(body, &e)
	var d struct{ Detail []struct{ Type any } }
	_ = json.Unmarshal(body, &d)
	found := []any{e.Error.Code, e.Error.Type}
	for _, x := range d.Detail {
		found = append(found, x.Type)
	}
	for _, v := range found {
		if s, ok := v.(string); ok && errorCodes[s] {
			return s
		}
	}
	return ""
}

// Short cuts a vector to its first dims values and puts each in 8 bits, by
// the vector's own largest value: cosine similarity needs no scale kept.
func Short(v []float32, dims int) []int8 {
	v = v[:min(dims, len(v))]
	var top float64
	for _, x := range v {
		top = max(top, math.Abs(float64(x)))
	}
	out := make([]int8, len(v))
	if top == 0 {
		return out
	}
	for i, x := range v {
		out[i] = int8(math.Round(float64(x) / top * 127))
	}
	return out
}

// Worker embeds queued items: it claims a batch, sends their texts, and
// stores the vectors. A failed request puts the batch back for a minute.
type Worker struct {
	Store    *store.Store
	Embedder Embedder
	Cfg      config.AnalysisEmbed

	// With an outside provider (Cfg.Provider, D-094): Outbound prepares
	// text as it may leave the service (analysis.privacy, as the prompts);
	// Allow checks the budget (route embed) before each request; each
	// answered request is logged with its cost at Pricing.
	Outbound func(text string, tags []textnorm.Span) string
	Allow    func(ctx context.Context, route string, est float64) (bool, error)
	Pricing  provider.Pricing

	deferredLogged time.Time
}

// budgetWait is how long a batch waits when the day's budget (or the
// embeddings' line) is reached; the budget is checked again then.
const budgetWait = 10 * time.Minute

// Run works until ctx ends. While the queue is empty it polls less and
// less often, up to IdlePoll.
func (w *Worker) Run(ctx context.Context) error {
	idle := &run.Idle{Min: w.Cfg.Poll, Max: w.Cfg.IdlePoll}
	if idle.Min <= 0 {
		idle.Min = time.Second
	}
	for ctx.Err() == nil {
		n, err := w.Once(ctx)
		if errors.Is(err, errDeferred) {
			// Not before the budget is checked again.
			select {
			case <-ctx.Done():
			case <-time.After(budgetWait):
			}
			continue
		}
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

// errDeferred: the budget is reached; the batch went back to the queue.
var errDeferred = errors.New("embed: budget reached")

// Once embeds one batch; it returns how many items it took off the queue.
func (w *Worker) Once(ctx context.Context) (int, error) {
	jobs, err := w.Store.ClaimEmbeds(ctx, max(w.Cfg.Batch, 1), w.Cfg.Lease, w.Cfg.SkipOld)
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
		if w.Outbound != nil {
			t = strings.TrimSpace(w.Outbound(j.Text, j.Spans))
		}
		texts = append(texts, cut(t, w.Cfg.MaxChars))
	}
	if err := w.Store.DropEmbeds(context.WithoutCancel(ctx), empty); err != nil {
		return 0, err
	}
	ametrics.Embedded.WithLabelValues("empty").Add(float64(len(empty)))
	if len(todo) == 0 {
		return len(empty), nil
	}
	ids := make([]string, len(todo))
	for i, j := range todo {
		ids[i] = j.ContentID
	}
	outside := w.Cfg.Provider != ""
	var est float64
	if outside {
		size := 0
		for _, t := range texts {
			size += len(t)
		}
		est = w.Pricing.Estimate(w.Cfg.Model, 0, size, 0, 0, false).HitUSD
		if w.Allow != nil {
			ok, err := w.Allow(ctx, core.RouteEmbed, est)
			if err != nil || !ok {
				if rerr := w.Store.ReleaseEmbeds(context.WithoutCancel(ctx), ids, budgetWait); rerr != nil {
					err = errors.Join(err, rerr)
				}
				if err == nil && time.Since(w.deferredLogged) >= budgetWait {
					slog.Info("analysis: embeddings wait, budget reached", "items", len(ids), "route", core.RouteEmbed)
					w.deferredLogged = time.Now()
				}
				ametrics.Embedded.WithLabelValues("deferred").Add(float64(len(ids)))
				if err == nil {
					err = errDeferred
				}
				return len(empty), err
			}
		}
	}
	start := time.Now()
	rctx, cancel := context.WithTimeout(ctx, w.Cfg.Timeout)
	vecs, tokens, err := w.Embedder.Embed(rctx, texts)
	cancel()
	if err == nil {
		for _, v := range vecs {
			if len(v) != w.Cfg.Dims {
				err = fmt.Errorf("%w: %d values, want %d (analysis.embed.dims)", errDims, len(v), w.Cfg.Dims)
				break
			}
		}
	}
	if outside && (err == nil || errors.Is(err, errDims)) {
		// Answered: billed, whatever its vectors.
		w.record(ctx, ids, tokens, est, time.Since(start))
	}
	if err != nil {
		ametrics.Embedded.WithLabelValues("failed").Add(float64(len(todo)))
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

// record logs an answered request on the embed route with its cost, so the
// day's spend and the embeddings' line count it.
func (w *Worker) record(ctx context.Context, ids []string, tokens int, est float64, lat time.Duration) {
	cost := w.Pricing.Cost(w.Cfg.Model, provider.Usage{InputTokens: tokens}, false)
	if err := w.Store.RecordCall(context.WithoutCancel(ctx), store.RequestRow{ID: uuid.New(), Route: core.RouteEmbed,
		Lane: core.LaneRealtime, Provider: w.Cfg.Provider, Model: w.Cfg.Model, ContentIDs: ids, EstCostUSD: est},
		store.RequestOutcome{Usage: [4]int{tokens, 0, 0, 0}, CostUSD: cost, LatencyMS: int(lat.Milliseconds())}); err != nil {
		slog.Warn("analysis: embeddings request not recorded", "err", err)
	}
	ametrics.Tokens.WithLabelValues(w.Cfg.Model, core.RouteEmbed, "input").Add(float64(tokens))
	ametrics.CostUSD.WithLabelValues(w.Cfg.Model, core.RouteEmbed).Add(cost)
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
