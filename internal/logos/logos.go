// Package logos calls the logo finder (deploy/logos; docs/design/logos.md):
// OWLv2 finds the places in a picture that hold a logo or an emblem, and
// SigLIP 2 turns each into a fingerprint, on our own server's processors.
// The server keeps nothing. No AI provider is involved and nothing is billed.
package logos

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrUnreadable: the server can't read the image. Trying again won't
	// help.
	ErrUnreadable = errors.New("logos: the server can't read the image")
	// ErrRefused: the server refused the request itself. Trying again won't
	// help.
	ErrRefused = errors.New("logos: request refused")
)

// Result is what the server found in one picture.
type Result struct {
	Finder   string `json:"finder"`
	Embedder string `json:"embedder"`
	// Width and Height of the picture as read: the boxes' frame.
	Width  int     `json:"width"`
	Height int     `json:"height"`
	Places []Place `json:"places"`
	// Millis: the server's time finding the places, and for the fingerprints.
	Millis struct {
		Find  float64 `json:"find"`
		Embed float64 `json:"embed"`
	} `json:"ms"`
}

// Place is one place that may hold a logo.
type Place struct {
	// Box: left, top, width and height in the picture's pixels.
	Box [4]float32 `json:"box"`
	// Score: how sure the finder is (0 to 1).
	Score float32 `json:"score"`
	// Vector: the fingerprint, of length 1.
	Vector []float32 `json:"vector"`
	// Crop: the place, a JPEG.
	Crop []byte `json:"crop"`
}

// Client calls the logo finder.
type Client struct {
	URL string
	// MinScore is how sure the finder must be for a place, MaxPlaces how many
	// a picture keeps (the surest). 0: the server's own.
	MinScore  float64
	MaxPlaces int
	HTTP      *http.Client
}

func (c *Client) do(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.URL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	h := c.HTTP
	if h == nil {
		h = http.DefaultClient
	}
	resp, err := h.Do(req) // #nosec G704 -- the operator's own server
	if err != nil {
		return 0, nil, fmt.Errorf("logos: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("logos: %w", err)
	}
	return resp.StatusCode, b, nil
}

// Find sends a picture's bytes and returns its places. ErrUnreadable and
// ErrRefused are final; other errors may pass on a retry.
func (c *Client) Find(ctx context.Context, img []byte) (*Result, error) {
	q := url.Values{}
	if c.MinScore > 0 {
		q.Set("min_score", strconv.FormatFloat(c.MinScore, 'g', -1, 64))
	}
	if c.MaxPlaces > 0 {
		q.Set("max_places", strconv.Itoa(c.MaxPlaces))
	}
	status, b, err := c.do(ctx, http.MethodPost, "/v1/logos?"+q.Encode(), img)
	if err != nil {
		return nil, err
	}
	switch status {
	case http.StatusOK:
	case http.StatusUnsupportedMediaType:
		return nil, ErrUnreadable
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusLengthRequired:
		return nil, fmt.Errorf("%w: status %d", ErrRefused, status)
	default:
		return nil, fmt.Errorf("logos: status %d", status)
	}
	var r Result
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("logos: answer: %w", err)
	}
	if err := r.check(); err != nil {
		return nil, fmt.Errorf("logos: answer: %w", err)
	}
	return &r, nil
}

// check refuses an answer whose places can't be stored as they are.
func (r *Result) check() error {
	if r.Finder == "" || r.Embedder == "" || r.Width <= 0 || r.Height <= 0 {
		return fmt.Errorf("models %q and %q, picture %dx%d", r.Finder, r.Embedder, r.Width, r.Height)
	}
	for i, p := range r.Places {
		if len(p.Vector) == 0 || len(p.Vector) != len(r.Places[0].Vector) {
			return fmt.Errorf("place %d: %d numbers", i, len(p.Vector))
		}
		if n := Likeness(p.Vector, p.Vector); !(n > 0.99 && n < 1.01) {
			return fmt.Errorf("place %d: a fingerprint of length %v", i, n)
		}
		if !bytes.HasPrefix(p.Crop, []byte{0xFF, 0xD8}) {
			return fmt.Errorf("place %d: crop is not a JPEG", i)
		}
		if !(p.Box[2] > 0 && p.Box[3] > 0) {
			return fmt.Errorf("place %d: empty box", i)
		}
	}
	return nil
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
			return fmt.Errorf("logos: the server didn't start in %s", d)
		case <-time.After(time.Second):
		}
	}
}

// Likeness is how alike two fingerprints are, -1 to 1.
func Likeness(a, b []float32) float32 {
	if len(a) != len(b) {
		return 0
	}
	var s float32
	for i := range a {
		s += a[i] * b[i]
	}
	return s
}

// Group puts fingerprints of the same logo together: again and again the two
// groups most alike, as long as their members' likeness is on average at
// least line. Rather two groups for one logo than two logos in one group. It
// returns the members' indexes, the largest groups first.
func Group(vs [][]float32, line float32) [][]int {
	n := len(vs)
	// like[i][j]: the average likeness of groups i and j.
	like := make([][]float32, n)
	groups := make([][]int, n)
	// best[i]: the group most like i.
	best := make([]int, n)
	for i, v := range vs {
		like[i] = make([]float32, n)
		groups[i] = []int{i}
		for j, other := range vs[:i] {
			l := Likeness(v, other)
			like[i][j], like[j][i] = l, l
		}
	}
	find := func(i int) {
		best[i] = -1
		for j := range n {
			if j != i && groups[j] != nil && (best[i] < 0 || like[i][j] > like[i][best[i]]) {
				best[i] = j
			}
		}
	}
	for i := range n {
		find(i)
	}
	for {
		a := -1
		for i := range n {
			if groups[i] != nil && best[i] >= 0 && (a < 0 || like[i][best[i]] > like[a][best[a]]) {
				a = i
			}
		}
		if a < 0 || like[a][best[a]] < line {
			break
		}
		b := best[a]
		na, nb := float32(len(groups[a])), float32(len(groups[b]))
		groups[a] = append(groups[a], groups[b]...)
		groups[b] = nil
		for j := range n {
			like[a][j] = (na*like[a][j] + nb*like[b][j]) / (na + nb)
			like[j][a] = like[a][j]
		}
		find(a)
		for j := range n {
			if j == a || groups[j] == nil {
				continue
			}
			// An average is never above both of its parts: only a group that
			// was closest to one of the two can have another closest one now.
			if best[j] == a || best[j] == b {
				find(j)
			}
		}
	}
	var out [][]int
	for _, g := range groups {
		if g != nil {
			slices.Sort(g)
			out = append(out, g)
		}
	}
	slices.SortStableFunc(out, func(x, y []int) int { return len(y) - len(x) })
	return out
}
