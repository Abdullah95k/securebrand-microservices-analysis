package anthropic

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
)

type fakeAPI struct {
	mu     sync.Mutex
	bodies []map[string]any
	paths  []string
	// lengths are the requests' announced body lengths (-1: not announced).
	lengths []int64
	status  int
	// refusal, when set, is the body sent with status.
	refusal string
	stop    string
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paths, f.lengths = append(f.paths, r.Method+" "+r.URL.Path), append(f.lengths, r.ContentLength)
	// SDK v2 sends the key as a bearer token (older versions: X-Api-Key).
	if r.Header.Get("Authorization") != "Bearer test-key" && r.Header.Get("X-Api-Key") != "test-key" {
		http.Error(w, `{"type":"error","error":{"type":"authentication_error","message":"bad key"}}`, http.StatusUnauthorized)
		return
	}
	if f.status != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(f.status)
		_, _ = io.WriteString(w, cmp.Or(f.refusal, `{"type":"error","error":{"type":"invalid_request_error","message":"nope"}}`))
		return
	}
	var body map[string]any
	if r.Body != nil {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
	}
	f.bodies = append(f.bodies, body)
	w.Header().Set("Content-Type", "application/json")
	msg := func(model string) string {
		stop := f.stop
		if stop == "" {
			stop = "end_turn"
		}
		return `{"id":"msg_1","type":"message","role":"assistant","model":"` + model + `","stop_reason":"` + stop + `",
			"content":[{"type":"thinking","thinking":"","signature":"s"},{"type":"text","text":"{\"items\":[]}"}],
			"usage":{"input_tokens":120,"output_tokens":40,"cache_read_input_tokens":2000,"cache_creation_input_tokens":0}}`
	}
	switch {
	case r.Method == "POST" && r.URL.Path == "/v1/messages":
		_, _ = io.WriteString(w, msg(body["model"].(string)))
	case r.Method == "POST" && r.URL.Path == "/v1/messages/batches":
		_, _ = io.WriteString(w, `{"id":"msgbatch_1","type":"message_batch","processing_status":"in_progress"}`)
	case r.Method == "GET" && r.URL.Path == "/v1/messages/batches/msgbatch_1":
		_, _ = io.WriteString(w, `{"id":"msgbatch_1","type":"message_batch","processing_status":"ended"}`)
	case r.Method == "GET" && r.URL.Path == "/v1/messages/batches/msgbatch_1/results":
		w.Header().Set("Content-Type", "application/x-jsonl")
		lines := []string{
			`{"custom_id":"r1","result":{"type":"succeeded","message":` + strings.ReplaceAll(msg("claude-haiku-5-5"), "\n", "") + `}}`,
			`{"custom_id":"r2","result":{"type":"errored","error":{"type":"error","error":{"type":"overloaded_error","message":"busy"}}}}`,
			`{"custom_id":"r3","result":{"type":"expired"}}`,
			`{"custom_id":"r4","result":{"type":"errored","error":{"type":"error","error":{"type":"invalid_request_error","message":"Your credit balance is too low to access the Anthropic API."}}}}`,
		}
		_, _ = io.WriteString(w, strings.Join(lines, "\n")+"\n")
	default:
		http.NotFound(w, r)
	}
}

func newTest(t *testing.T) (*Provider, *fakeAPI) {
	t.Helper()
	api := &fakeAPI{}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	return New(Config{APIKey: "test-key", BaseURL: srv.URL, Timeout: 5 * time.Second, MaxRetries: 0}), api
}

func req(model, thinking string) provider.Request {
	return provider.Request{ID: "r1", Model: model, System: "SYSTEM", User: "USER", MaxTokens: 1000, Effort: "low", Thinking: thinking,
		Schema: map[string]any{"type": "object"}, Images: []provider.Image{{MediaType: "image/jpeg", Data: []byte{1, 2, 3}}}}
}

func TestCompleteRequestShape(t *testing.T) {
	p, api := newTest(t)
	resp, err := p.Complete(context.Background(), req("claude-haiku-5-5", "off"))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Text != `{"items":[]}` || resp.Usage.InputTokens != 120 || resp.Usage.CacheReadTokens != 2000 || resp.Refused || resp.Model != "claude-haiku-5-5" {
		t.Fatalf("response %+v", resp)
	}
	b := api.bodies[0]
	sys := b["system"].([]any)[0].(map[string]any)
	if sys["text"] != "SYSTEM" || sys["cache_control"].(map[string]any)["type"] != "ephemeral" {
		t.Fatalf("system %v", sys)
	}
	oc := b["output_config"].(map[string]any)
	if oc["effort"] != "low" || oc["format"].(map[string]any)["type"] != "json_schema" {
		t.Fatalf("output_config %v", oc)
	}
	if b["thinking"].(map[string]any)["type"] != "disabled" {
		t.Fatalf("thinking %v", b["thinking"])
	}
	content := b["messages"].([]any)[0].(map[string]any)["content"].([]any)
	if content[0].(map[string]any)["type"] != "image" || content[1].(map[string]any)["text"] != "USER" {
		t.Fatalf("content %v", content)
	}
	if _, ok := b["temperature"]; ok {
		t.Fatal("sampling parameters must not be sent")
	}
}

func TestThinkingPerModel(t *testing.T) {
	for _, c := range []struct{ model, mode, want string }{
		{"claude-haiku-5-5", "off", "disabled"},
		{"claude-sonnet-5-5", "off", "between_tools"},
		{"claude-opus-5-5", "off", ""}, // cannot be disabled: left to effort
		{"claude-opus-5-5", "adaptive", "adaptive"},
		{"claude-haiku-5-5", "", ""},
	} {
		p, api := newTest(t)
		if _, err := p.Complete(context.Background(), req(c.model, c.mode)); err != nil {
			t.Fatal(err)
		}
		got := ""
		if th, ok := api.bodies[0]["thinking"].(map[string]any); ok {
			got, _ = th["type"].(string)
		}
		if got != c.want {
			t.Errorf("%s %s: thinking %q, want %q", c.model, c.mode, got, c.want)
		}
	}
}

func TestRefusalAndErrors(t *testing.T) {
	p, api := newTest(t)
	api.stop = "refusal"
	resp, err := p.Complete(context.Background(), req("claude-haiku-5-5", "off"))
	if err != nil || !resp.Refused {
		t.Fatalf("refusal %+v %v", resp, err)
	}
	api.stop = "max_tokens"
	if resp, _ := p.Complete(context.Background(), req("claude-haiku-5-5", "off")); !resp.Truncated {
		t.Fatal("truncation")
	}
	api.status = 400
	_, err = p.Complete(context.Background(), req("claude-haiku-5-5", "off"))
	var pe *provider.Error
	if !errors.As(err, &pe) || pe.Status != 400 || pe.Retryable {
		t.Fatalf("400 must be permanent: %v", err)
	}
	api.status = 529
	if _, err := p.Complete(context.Background(), req("claude-haiku-5-5", "off")); !provider.Retryable(err) {
		t.Fatalf("529 must be retryable: %v", err)
	}
}

func TestBatchFlow(t *testing.T) {
	p, api := newTest(t)
	ctx := context.Background()
	r2 := req("claude-haiku-5-5", "off")
	r2.ID = "r2"
	id, err := p.SubmitBatch(ctx, []provider.Request{req("claude-haiku-5-5", "off"), r2})
	if err != nil || id != "msgbatch_1" {
		t.Fatalf("submit %s %v", id, err)
	}
	reqs := api.bodies[0]["requests"].([]any)
	first := reqs[0].(map[string]any)
	if first["custom_id"] != "r1" || first["params"].(map[string]any)["output_config"] == nil {
		t.Fatalf("batch request %v", first)
	}
	done, err := p.BatchDone(ctx, id)
	if err != nil || !done {
		t.Fatalf("done %v %v", done, err)
	}
	res, err := p.BatchResults(ctx, id)
	if err != nil || len(res) != 4 {
		t.Fatalf("results %d %v", len(res), err)
	}
	if res[0].ID != "r1" || res[0].Response == nil || res[0].Response.Usage.OutputTokens != 40 || res[0].Err != nil {
		t.Fatalf("succeeded %+v", res[0])
	}
	if res[1].Err == nil || !provider.Retryable(res[1].Err) || res[2].Err == nil {
		t.Fatalf("errored/expired %+v %+v", res[1], res[2])
	}
}

// TestBatchFromFile: a batch sent from a file is the one SubmitBatch sends,
// with its length announced; after an overload it can be sent again.
func TestBatchFromFile(t *testing.T) {
	p, api := newTest(t)
	ctx := context.Background()
	r2 := req("claude-haiku-5-5", "off")
	r2.ID, r2.User = "r2", `"quoted" <b>نص</b>`
	reqs := []provider.Request{req("claude-haiku-5-5", "off"), r2}
	if _, err := p.SubmitBatch(ctx, reqs); err != nil {
		t.Fatal(err)
	}
	f, err := p.NewBatchFile(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	for _, r := range reqs {
		if err := f.Add(r); err != nil {
			t.Fatal(err)
		}
	}
	api.status = 529
	if _, err := f.Submit(ctx); !provider.Retryable(err) {
		t.Fatalf("529 must be retryable: %v", err)
	}
	api.status = 0
	id, err := f.Submit(ctx)
	if err != nil || id != "msgbatch_1" {
		t.Fatalf("submit %s %v", id, err)
	}
	if len(api.bodies) != 2 || !reflect.DeepEqual(api.bodies[0], api.bodies[1]) {
		t.Fatalf("the file's batch differs:\n%v\n%v", api.bodies[0], api.bodies[len(api.bodies)-1])
	}
	if n := api.lengths[len(api.lengths)-1]; n < f.Size() {
		t.Fatalf("announced %d bytes of at least %d", n, f.Size())
	}
}

// TestNoCredit: an account without credit, or at a spending limit, is told
// apart from a request at fault, one at a time and in a batch.
func TestNoCredit(t *testing.T) {
	refusal := func(kind, message, details string) string {
		return `{"type":"error","error":{"type":"` + kind + `","message":"` + message + `"` + details + `},"request_id":"req_1"}`
	}
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"balance", 400, refusal("invalid_request_error", "Your credit balance is too low to access the Anthropic API. Please go to Plans & Billing.", ""), true},
		{"the owner's limit", 400, refusal("invalid_request_error", "You have reached your specified API usage limits.", ""), true},
		{"the workspace's limit", 400, refusal("invalid_request_error", "You have reached your specified workspace API usage limits.", ""), true},
		{"billing", 402, refusal("billing_error", "Payment required", ""), true},
		{"the month's limit", 429, refusal("rate_limit_error", "Too much", `,"details":{"error_code":"enforced_spend_limit_reached"}`), true},
		{"too fast", 429, refusal("rate_limit_error", "Too fast", ""), false},
		{"the request's fault", 400, refusal("invalid_request_error", "max_tokens: too large", ""), false},
		{"the words elsewhere", 500, refusal("api_error", "credit balance is too low", ""), false},
		{"no answer of the API's own", 502, "<html>", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, api := newTest(t)
			api.status, api.refusal = tc.status, tc.body
			_, err := p.Complete(context.Background(), req("claude-haiku-5-5", "off"))
			if got := errors.Is(err, provider.ErrNoCredit); got != tc.want {
				t.Fatalf("no credit %v, want %v: %v", got, tc.want, err)
			}
			if tc.want && provider.Retryable(err) {
				t.Error("retryable: another provider would step in")
			}
		})
	}
	p, _ := newTest(t)
	res, err := p.BatchResults(context.Background(), "msgbatch_1")
	if err != nil || len(res) != 4 {
		t.Fatalf("%d results, %v", len(res), err)
	}
	for i, want := range []bool{false, false, false, true} {
		if got := errors.Is(res[i].Err, provider.ErrNoCredit); got != want {
			t.Errorf("result %s: no credit %v, want %v: %v", res[i].ID, got, want, res[i].Err)
		}
	}
}
