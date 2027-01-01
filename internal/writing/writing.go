// Package writing calls our own reader of the writing in pictures
// (deploy/ocr): small open models that find the lines and read Arabic, Latin
// letters and digits, on our own server's processors. The server keeps
// nothing. No AI provider is involved and nothing is billed.
package writing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ErrUnreadable: the server can't read the image. Trying again won't help.
var ErrUnreadable = errors.New("writing: the server can't read the image")

// Result is what stands in one picture.
type Result struct {
	// Reader names the models.
	Reader string `json:"reader"`
	// Text: all lines, as they are read.
	Text string `json:"text"`
}

// Client calls the reader.
type Client struct {
	URL  string
	HTTP *http.Client // nil: http.DefaultClient
}

func (c *Client) do(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.URL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, fmt.Errorf("writing: %w", err)
	}
	h := c.HTTP
	if h == nil {
		h = http.DefaultClient
	}
	resp, err := h.Do(req) // #nosec G704 -- the operator's own server
	if err != nil {
		return 0, nil, fmt.Errorf("writing: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("writing: %w", err)
	}
	return resp.StatusCode, b, nil
}

// Read sends a picture's bytes and returns its writing. ErrUnreadable is
// final; other errors may pass on a retry.
func (c *Client) Read(ctx context.Context, img []byte) (*Result, error) {
	status, b, err := c.do(ctx, http.MethodPost, "/v1/text", img)
	switch {
	case err != nil:
		return nil, err
	case status == http.StatusUnsupportedMediaType:
		return nil, ErrUnreadable
	case status != http.StatusOK:
		return nil, fmt.Errorf("writing: status %d", status)
	}
	var r Result
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("writing: answer: %w", err)
	}
	if r.Reader == "" {
		return nil, errors.New("writing: an answer without the reader's name")
	}
	return &r, nil
}

// Wait waits until the server answers, at most for d.
func (c *Client) Wait(ctx context.Context, d time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	for {
		status, _, err := c.do(ctx, http.MethodGet, "/healthz", nil)
		if err == nil && status == http.StatusOK {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("writing: the reader didn't start in %s", d)
		case <-time.After(time.Second):
		}
	}
}
