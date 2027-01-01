package embed_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/embed"
)

// TestReranker: the text goes once with every candidate, to the address beside
// the OpenAI-compatible one; an error repeats nothing that was sent.
func TestReranker(t *testing.T) {
	var answer string
	status := 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Queries, Documents []string
			Instruction        string
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
		}
		if r.URL.Path != "/v1/inference/Qwen/R" || r.Header.Get("Authorization") != "Bearer secret" || in.Instruction != "what fits" ||
			!slices.Equal(in.Queries, []string{"الكهرباء", "الكهرباء"}) || !slices.Equal(in.Documents, []string{"power", "water"}) {
			t.Errorf("asked %s %+v", r.URL.Path, in)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(answer))
	}))
	defer srv.Close()
	r := embed.Reranker{BaseURL: srv.URL + "/v1/openai/", APIKey: "secret", Model: "Qwen/R", Instruct: "what fits"}
	ask := func() (embed.Scored, error) {
		return r.Score(context.Background(), "الكهرباء", []string{"power", "water"})
	}
	answer = `{"scores":[0.9,0.1],"input_tokens":42,"inference_status":{"cost":0.001,"tokens_input":42}}`
	if got, err := ask(); err != nil || !slices.Equal(got.Scores, []float64{0.9, 0.1}) || got.Tokens != 42 || got.USD != 0.001 {
		t.Errorf("%+v, %v", got, err)
	}
	for _, bad := range []string{`{"scores":[0.9],"input_tokens":42}`, `{}`, `no`} {
		answer = bad
		if got, err := ask(); err == nil {
			t.Errorf("%s: %+v", bad, got)
		}
	}
	status, answer = 422, `{"detail":[{"type":"value_error","input":"الكهرباء"}]}`
	_, err := ask()
	var s *embed.StatusError
	if !errors.As(err, &s) || s.Status != 422 || s.Code != "value_error" || strings.Contains(err.Error(), "الكهرباء") {
		t.Errorf("error %v", err)
	}
}
