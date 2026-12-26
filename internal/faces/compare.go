package faces

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// Compare calls the comparison's server (D-133, deploy/faces/compare.py):
// a stored crop in, one vector per face model out. A test's only; the live
// face server has no such request.
type Compare struct {
	URL  string
	HTTP *http.Client
}

// Vectors are one crop's, by model, L2-normalised, with each model's
// milliseconds.
type Vectors struct {
	Vectors map[string][]float32 `json:"vectors"`
	Millis  map[string]float64   `json:"ms"`
}

// Models names the server's models, today's first.
func (c *Compare) Models(ctx context.Context) ([]string, error) {
	var r struct {
		Models []string `json:"models"`
	}
	if err := c.call(ctx, http.MethodGet, "/healthz", nil, &r); err != nil {
		return nil, err
	}
	if len(r.Models) == 0 || r.Models[0] != Embedder {
		return nil, fmt.Errorf("faces compare: the server's first model isn't today's, %s", Embedder)
	}
	return r.Models, nil
}

// Embed gives the crop's vectors by the models named. ErrUnreadable: it
// isn't a crop.
func (c *Compare) Embed(ctx context.Context, crop []byte, models []string) (Vectors, error) {
	var r Vectors
	if err := c.call(ctx, http.MethodPost, "/v1/vectors?models="+url.QueryEscape(strings.Join(models, ",")), crop, &r); err != nil {
		return r, err
	}
	for _, m := range models {
		if len(r.Vectors[m]) == 0 {
			return r, errors.New("faces compare: a model gave no vector")
		}
	}
	return r, nil
}

func (c *Compare) call(ctx context.Context, method, path string, body []byte, into any) error {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.URL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(req) // #nosec G704 -- the operator's own server, beside the command
	if err != nil {
		return fmt.Errorf("faces compare: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("faces compare: %w", err)
	}
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnsupportedMediaType:
		return ErrUnreadable
	default:
		return fmt.Errorf("faces compare: status %d: %s", resp.StatusCode, serverError(b))
	}
	if err := json.Unmarshal(b, into); err != nil {
		return fmt.Errorf("faces compare: %w", err)
	}
	return nil
}
