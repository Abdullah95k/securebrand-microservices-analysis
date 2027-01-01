package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Reranker calls a model that reads a text together with one candidate at a
// time and says how well the two fit, through DeepInfra's own inference
// endpoint. It takes one pair for each score: the text is sent, read and paid
// for once a candidate. The key goes in the Authorization header only.
type Reranker struct {
	// BaseURL is the provider's OpenAI-compatible address
	// (https://host/v1/openai); the endpoint stands beside it.
	BaseURL string
	APIKey  string
	Model   string
	// Instruct tells the model what "fits" means.
	Instruct string
	HTTP     *http.Client
}

// Scored is a reranker's answer.
type Scored struct {
	// Scores are 0 to 1, one for each candidate, in order.
	Scores []float64
	Tokens int
	// USD is what the server says it cost; 0: it doesn't say.
	USD float64
}

// Score says how well each candidate fits the text.
func (r *Reranker) Score(ctx context.Context, text string, candidates []string) (Scored, error) {
	texts := make([]string, len(candidates))
	for i := range texts {
		texts[i] = text
	}
	in := map[string]any{"queries": texts, "documents": candidates}
	if r.Instruct != "" {
		in["instruction"] = r.Instruct
	}
	body, err := json.Marshal(in)
	if err != nil {
		return Scored{}, err
	}
	url := strings.TrimSuffix(strings.TrimRight(r.BaseURL, "/"), "/openai") + "/inference/" + r.Model
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return Scored{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if r.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+r.APIKey)
	}
	hc := r.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return Scored{}, fmt.Errorf("rerank: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return Scored{}, fmt.Errorf("rerank: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return Scored{}, &StatusError{Status: resp.StatusCode, Code: errorCode(b)}
	}
	var out struct {
		Scores []float64 `json:"scores"`
		Tokens int       `json:"input_tokens"`
		Status struct {
			Cost   float64 `json:"cost"`
			Tokens int     `json:"tokens_input"`
		} `json:"inference_status"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return Scored{}, fmt.Errorf("rerank: answer: %w", err)
	}
	if len(out.Scores) != len(candidates) {
		return Scored{}, fmt.Errorf("rerank: %d scores for %d candidates", len(out.Scores), len(candidates))
	}
	return Scored{Scores: out.Scores, Tokens: max(out.Tokens, out.Status.Tokens), USD: out.Status.Cost}, nil
}
