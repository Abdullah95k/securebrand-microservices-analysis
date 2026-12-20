// Package faces calls the face server (REQ-028, the owner's D-095):
// OpenCV's YuNet finds the faces in an image and SFace turns each into a
// 128-number vector, on the cluster's CPUs (deploy/faces; the chart's
// faces.enabled). The server keeps nothing; the caller stores what it
// needs. No AI provider is involved and nothing is billed.
package faces

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
)

// Dims is the length of SFace's vectors.
const Dims = 128

// Detector and Embedder name the server's models, kept with every face; a
// vector is only ever compared with vectors of the same embedder.
const (
	Detector = "yunet-2023mar"
	Embedder = "sface-2021dec"
)

var (
	// ErrUnreadable: the server can't read the image (not a format OpenCV
	// reads, or larger than its pixel limit). Trying again won't help.
	ErrUnreadable = errors.New("faces: the server can't read the image")
	// ErrRefused: the server refused the request itself (too large, or a
	// setting out of range). Trying again won't help.
	ErrRefused = errors.New("faces: request refused")
)

// Params are what a face must be to be kept (analysis.faces); they go with
// every request.
type Params struct {
	MinFacePx     int
	MinScore      float64
	MaxYaw        float64
	MinSharpness  float64
	MaxFaces      int
	DetectMaxSide int
	CropQuality   int
}

// ParamsFrom takes the settings from analysis.faces.
func ParamsFrom(c config.AnalysisFaces) Params {
	return Params{MinFacePx: c.MinFacePx, MinScore: c.MinScore, MaxYaw: c.MaxYaw, MinSharpness: c.MinSharpness,
		MaxFaces: c.MaxFaces, DetectMaxSide: c.DetectMaxSide, CropQuality: c.CropQuality}
}

func (p Params) query() string {
	v := url.Values{}
	f := func(x float64) string { return strconv.FormatFloat(x, 'g', -1, 64) }
	v.Set("min_face_px", strconv.Itoa(p.MinFacePx))
	v.Set("min_score", f(p.MinScore))
	v.Set("max_yaw", f(p.MaxYaw))
	v.Set("min_sharpness", f(p.MinSharpness))
	v.Set("max_faces", strconv.Itoa(p.MaxFaces))
	v.Set("det_max_side", strconv.Itoa(p.DetectMaxSide))
	v.Set("crop_quality", strconv.Itoa(p.CropQuality))
	return v.Encode()
}

// Result is what the server found in one image.
type Result struct {
	Detector string `json:"detector"`
	Embedder string `json:"embedder"`
	// Width and Height of the image as read (its EXIF orientation applied):
	// the boxes' frame.
	Width  int `json:"width"`
	Height int `json:"height"`
	// Found: faces at the detector's min_score, kept or not.
	Found   int    `json:"found"`
	Skipped Skips  `json:"skipped"`
	Faces   []Face `json:"faces"`
	// Millis: the server's time decoding, detecting, and aligning and
	// embedding the kept faces.
	Millis struct {
		Decode float64 `json:"decode"`
		Detect float64 `json:"detect"`
		Embed  float64 `json:"embed"`
	} `json:"ms"`
}

// Skips counts the faces found but not kept: too small, turned too far,
// over max_faces, or blurred.
type Skips struct {
	Small     int `json:"small"`
	Turned    int `json:"turned"`
	OverLimit int `json:"over_limit"`
	Blurred   int `json:"blurred"`
}

// Face is one kept face.
type Face struct {
	// Box: left, top, width and height in the image's pixels.
	Box [4]float32 `json:"box"`
	// Landmarks: right eye, left eye, nose tip, right and left mouth
	// corners, in the image's pixels.
	Landmarks [5][2]float32 `json:"landmarks"`
	// Score: the detector's confidence (0 to 1).
	Score float32 `json:"score"`
	// Yaw: how far the face is turned (0 facing the camera, about 0.5 in
	// profile; signed). Roll: the eye line's angle in degrees.
	Yaw  float32 `json:"yaw"`
	Roll float32 `json:"roll"`
	// Sharpness: the variance of the Laplacian of the crop.
	Sharpness float32 `json:"sharpness"`
	// Vector: SFace's 128 numbers, L2-normalised (cosine similarity is the
	// dot product).
	Vector []float32 `json:"vector"`
	// Crop: the face aligned to 112x112 (ArcFace's 5-point template), JPEG.
	Crop []byte `json:"crop"`
}

// sharpRef is the sharpness at which a crop counts as fully sharp in
// Quality; to be set from real faces in F2.
const sharpRef = 100

// Quality is a face's fitness for comparing, 0 to 1: the detector's
// confidence, lowered for a blurred crop and for a turned face. It chooses
// a video's best face per person and a person's reference faces.
func (f Face) Quality() float32 {
	sharp := math.Min(1, float64(f.Sharpness)/sharpRef)
	turned := math.Max(0, 1-math.Abs(float64(f.Yaw))/0.6)
	q := float64(f.Score) * sharp * turned
	return float32(math.Max(0, math.Min(1, q)))
}

// Similarity is the cosine similarity of two faces' vectors (normalised:
// their dot product), -1 to 1.
func Similarity(a, b []float32) float32 {
	if len(a) != len(b) {
		return 0
	}
	var s float64
	for i := range a {
		s += float64(a[i]) * float64(b[i])
	}
	return float32(s)
}

// Client calls the face server.
type Client struct {
	URL    string
	Params Params
	// HTTP: its Timeout bounds one request (analysis.faces.timeout).
	HTTP *http.Client
}

// New makes a client from analysis.faces.
func New(c config.AnalysisFaces) *Client {
	return &Client{URL: c.URL, Params: ParamsFrom(c), HTTP: &http.Client{Timeout: c.Timeout}}
}

func (c *Client) http() *http.Client {
	if c.HTTP == nil {
		return http.DefaultClient
	}
	return c.HTTP
}

// Detect sends an image's bytes (JPEG, PNG, WebP, BMP or TIFF) and returns
// the faces kept under c.Params. ErrUnreadable and ErrRefused are final;
// other errors may pass on a retry.
func (c *Client) Detect(ctx context.Context, img []byte) (*Result, error) {
	start := time.Now()
	r, outcome, err := c.detect(ctx, img)
	ametrics.FacesRequests.WithLabelValues(outcome).Inc()
	ametrics.FacesRequestSecs.WithLabelValues().Observe(time.Since(start).Seconds())
	if err != nil {
		return nil, err
	}
	ametrics.Faces.WithLabelValues("kept").Add(float64(len(r.Faces)))
	ametrics.Faces.WithLabelValues("small").Add(float64(r.Skipped.Small))
	ametrics.Faces.WithLabelValues("turned").Add(float64(r.Skipped.Turned))
	ametrics.Faces.WithLabelValues("over_limit").Add(float64(r.Skipped.OverLimit))
	ametrics.Faces.WithLabelValues("blurred").Add(float64(r.Skipped.Blurred))
	return r, nil
}

func (c *Client) detect(ctx context.Context, img []byte) (*Result, string, error) {
	u := strings.TrimRight(c.URL, "/") + "/v1/faces?" + c.Params.query()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(img))
	if err != nil {
		return nil, "error", err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := c.http().Do(req) // #nosec G704 -- the operator-configured face server (analysis.faces.url)
	if err != nil {
		return nil, "error", fmt.Errorf("faces: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	// 30 kept faces with their crops and vectors fit in well under 1 MiB.
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, "error", fmt.Errorf("faces: %w", err)
	}
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnsupportedMediaType:
		return nil, "unreadable", ErrUnreadable
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusLengthRequired:
		return nil, "refused", fmt.Errorf("%w: status %d: %s", ErrRefused, resp.StatusCode, serverError(b))
	default:
		return nil, "error", fmt.Errorf("faces: status %d: %s", resp.StatusCode, serverError(b))
	}
	var r Result
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, "error", fmt.Errorf("faces: answer: %w", err)
	}
	if err := r.check(); err != nil {
		return nil, "error", fmt.Errorf("faces: answer: %w", err)
	}
	return &r, "ok", nil
}

// check refuses an answer whose faces can't be stored as they are.
func (r *Result) check() error {
	if r.Embedder != Embedder || r.Detector != Detector {
		return fmt.Errorf("models %s and %s, want %s and %s", r.Detector, r.Embedder, Detector, Embedder)
	}
	if r.Width <= 0 || r.Height <= 0 || r.Found < len(r.Faces) {
		return fmt.Errorf("image %dx%d with %d of %d faces found", r.Width, r.Height, len(r.Faces), r.Found)
	}
	for i, f := range r.Faces {
		if len(f.Vector) != Dims {
			return fmt.Errorf("face %d: %d numbers, want %d", i, len(f.Vector), Dims)
		}
		if n := Similarity(f.Vector, f.Vector); n < 0.99 || n > 1.01 {
			return fmt.Errorf("face %d: vector not normalised (%v)", i, n)
		}
		if len(f.Crop) < 3 || f.Crop[0] != 0xFF || f.Crop[1] != 0xD8 {
			return fmt.Errorf("face %d: crop is not a JPEG", i)
		}
		if f.Box[2] <= 0 || f.Box[3] <= 0 {
			return fmt.Errorf("face %d: empty box", i)
		}
	}
	return nil
}

// Health asks the server whether it is up and which models it runs.
func (c *Client) Health(ctx context.Context) (detector, embedder string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.URL, "/")+"/healthz", nil)
	if err != nil {
		return "", "", err
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return "", "", fmt.Errorf("faces: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return "", "", fmt.Errorf("faces: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("faces: health: status %d: %s", resp.StatusCode, serverError(b))
	}
	var h struct {
		Detector string `json:"detector"`
		Embedder string `json:"embedder"`
	}
	if err := json.Unmarshal(b, &h); err != nil {
		return "", "", fmt.Errorf("faces: health: %w", err)
	}
	return h.Detector, h.Embedder, nil
}

// serverError is the server's own message, short.
func serverError(b []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(b, &e) == nil && e.Error != "" {
		return e.Error
	}
	return strings.TrimSpace(string(b[:min(len(b), 200)]))
}
