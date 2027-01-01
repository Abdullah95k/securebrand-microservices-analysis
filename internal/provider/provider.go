// Package provider abstracts LLM providers: one request returns one JSON
// answer validated against a schema. Implementations: anthropic (official
// Go SDK, Message Batches), openaicompat (OpenAI, Gemini's compatible
// endpoint, self-hosted vLLM or Whisper servers) and fake (deterministic,
// for tests and the local stack).
package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Image is an image attached to a request.
type Image struct {
	MediaType string // image/jpeg, image/png, ...
	Data      []byte
}

// Request is one model call.
type Request struct {
	// ID identifies the request (the custom id inside a batch).
	ID    string
	Model string
	// System is the static instruction prefix; providers cache it.
	System     string
	User       string
	Images     []Image
	Schema     map[string]any
	SchemaName string
	MaxTokens  int
	// Effort: low | medium | high | "" (provider default).
	Effort string
	// Thinking: off | adaptive.
	Thinking string
	// The rest is for openai_compat servers alone. Temperature: nil is the
	// server's own. NoThink tells the model's chat template not to think, for
	// a server where Effort can't. JSONObject asks for any JSON object when
	// Schema is nil.
	Temperature *float64
	NoThink     bool
	JSONObject  bool
}

// Usage is the provider-reported token usage.
type Usage struct {
	InputTokens      int
	OutputTokens     int
	CacheReadTokens  int
	CacheWriteTokens int
}

// Add sums usages.
func (u Usage) Add(o Usage) Usage {
	return Usage{u.InputTokens + o.InputTokens, u.OutputTokens + o.OutputTokens,
		u.CacheReadTokens + o.CacheReadTokens, u.CacheWriteTokens + o.CacheWriteTokens}
}

// Response is one model answer.
type Response struct {
	ID         string
	Text       string
	Usage      Usage
	StopReason string
	// Refused: the model declined (safety classifiers).
	Refused bool
	// Truncated: the answer hit max_tokens.
	Truncated bool
	Model     string
	Latency   time.Duration
	// ThinkingTokens is the part of the output the model thought in, and
	// CostUSD what the provider says the request cost (0: it didn't say).
	// openai_compat only.
	ThinkingTokens int
	CostUSD        float64
}

// Provider runs real-time requests.
type Provider interface {
	Name() string
	Complete(ctx context.Context, req Request) (*Response, error)
}

// BatchResult is one request's outcome inside a finished batch. Err is set
// when the request errored, expired or was cancelled: retry it.
type BatchResult struct {
	ID       string
	Response *Response
	Err      error
}

// Batcher runs requests through a provider's batch API (cheaper, slower).
type Batcher interface {
	SubmitBatch(ctx context.Context, reqs []Request) (string, error)
	// BatchDone reports whether the batch finished processing.
	BatchDone(ctx context.Context, batchID string) (bool, error)
	BatchResults(ctx context.Context, batchID string) ([]BatchResult, error)
}

// BatchStatus is a provider batch's state as the provider reports it: no
// content, only counts and times.
type BatchStatus struct {
	Status                                            string
	Processing, Succeeded, Errored, Canceled, Expired int64
	CreatedAt, EndedAt, ExpiresAt                     time.Time
}

// BatchStatuser reports a batch's state (sb-analysis batches).
type BatchStatuser interface {
	BatchStatus(ctx context.Context, batchID string) (BatchStatus, error)
}

// Transcriber turns speech into text.
type Transcriber interface {
	Transcribe(ctx context.Context, audio []byte, filename, language string) (string, error)
}

// PieceTranscriber is a Transcriber that also takes a limit on the text, for
// sound sent in pieces (package speech). full: the text reached the limit, so
// it probably breaks off.
type PieceTranscriber interface {
	TranscribePiece(ctx context.Context, audio []byte, filename, language string, maxTokens int) (text string, full bool, err error)
}

// ErrUnavailable: no speech-to-text server could be reached (down, or not
// ready yet). Nothing about the audio is wrong: the caller tries again later
// without counting it against the file.
var ErrUnavailable = errors.New("provider: no server reachable")

// ErrNoCredit: the provider takes no paid request now, because the account's
// money is used up or a spending limit of it is reached. Nothing is wrong with
// the request: whoever has one keeps it, without counting a try, until the
// provider takes requests again.
var ErrNoCredit = errors.New("provider: the account has no credit left")

// Error classifies provider failures for retries and circuit breakers.
type Error struct {
	Status int
	// Retryable: rate limits, overload, server and network errors.
	Retryable bool
	// NoCredit: the error is ErrNoCredit. It isn't Retryable: no other
	// provider steps in, and no circuit opens.
	NoCredit bool
	Err      error
}

func (e *Error) Error() string {
	if e.Status > 0 {
		return fmt.Sprintf("provider: status %d: %v", e.Status, e.Err)
	}
	return fmt.Sprintf("provider: %v", e.Err)
}

func (e *Error) Unwrap() error { return e.Err }

// Is makes an error about the account's money ErrNoCredit.
func (e *Error) Is(target error) bool { return e.NoCredit && target == ErrNoCredit }

// Refused is the error for a provider's answer with status (0 inside a
// batch's results), its error's kind, its code and its message.
func Refused(status int, kind, code, message string, err error) *Error {
	if noCredit(status, kind, code, message) {
		return &Error{Status: status, NoCredit: true, Err: err}
	}
	return &Error{Status: status, Retryable: StatusRetryable(status), Err: err}
}

// noCreditSays are what Anthropic's messages say when the account's credit, or
// a limit its owner set, is used up. Those come as a 400 like any request at
// fault, without a code of their own, so only the words tell.
var noCreditSays = []string{"credit balance is too low", "specified api usage limits", "specified workspace api usage limits"}

func noCredit(status int, kind, code, message string) bool {
	if status == http.StatusPaymentRequired || kind == "billing_error" || code == "enforced_spend_limit_reached" {
		return true
	}
	if status != 0 && status != http.StatusBadRequest {
		return false
	}
	message = strings.ToLower(message)
	return slices.ContainsFunc(noCreditSays, func(says string) bool { return strings.Contains(message, says) })
}

// Retryable reports whether err is worth retrying later. Unknown errors
// count as retryable (network trouble); only a provider's explicit
// rejection of the request (4xx other than 408/409/429) is not.
func Retryable(err error) bool {
	if err == nil {
		return false
	}
	var pe *Error
	if errors.As(err, &pe) {
		return pe.Retryable
	}
	return !errors.Is(err, context.Canceled)
}

// StatusRetryable classifies an HTTP status.
func StatusRetryable(status int) bool {
	return status == 408 || status == 409 || status == 429 || status >= 500
}
