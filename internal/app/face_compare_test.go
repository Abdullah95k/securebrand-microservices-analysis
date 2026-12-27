package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/faces"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/s3x"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
)

// TestCompareFaces: every crop of the sample gets every model's vectors; a
// failure stops the run without losing any, the next start asks for what is
// missing only; a crop that is gone or can't be read is passed over.
func TestCompareFaces(t *testing.T) {
	db := testenv.Postgres(t)
	ctx := context.Background()
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	a := &App{Cfg: cfg, Store: store.New(db, time.UTC)}
	if err := a.Store.EnsureFaces(ctx); errors.Is(err, store.ErrNoVector) {
		t.Skipf("no pgvector in the test database: %v", err)
	} else if err != nil {
		t.Fatal(err)
	}
	crops := map[string][]byte{}
	vector := func(i, dims int) []float32 {
		v := make([]float32, dims)
		v[i] = 1
		return v
	}
	for i := range 4 { // four pictures of two people
		sha := fmt.Sprintf("%064x", i)
		var fs []store.StoredFace
		for j := range 2 {
			key := fmt.Sprintf("%s/%d.jpg", sha, j)
			crops[key] = []byte(fmt.Sprint(2*i + j))
			fs = append(fs, store.StoredFace{Index: j, Box: [4]float32{0, 0, 90, 90}, Score: 0.9, Quality: 0.5, Embedder: faces.Embedder,
				Vector: vector(2*i+j, faces.Dims), CropKey: key})
		}
		if _, err := a.Store.StoreFaces(ctx, store.FaceFile{SHA256: sha, Status: store.FacesChecked, Embedder: faces.Embedder, Frames: 1, Found: 2, Kept: 2}, fs,
			core.MediaJob{MediaID: fmt.Sprint("m", i), Platform: "tiktok", OwnerContentID: "tiktok:post:1", Kind: "image"}); err != nil {
			t.Fatal(err)
		}
	}
	delete(crops, fmt.Sprintf("%064x/0.jpg", 0))
	crops[fmt.Sprintf("%064x/1.jpg", 0)] = []byte("no crop")

	models := []string{faces.Embedder, "other"}
	var asked, broken atomic.Int64
	var again atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			_ = json.NewEncoder(w).Encode(map[string]any{"models": models})
			return
		}
		b, _ := io.ReadAll(r.Body)
		var n int
		if _, err := fmt.Sscan(string(b), &n); err != nil {
			http.Error(w, `{"error":"no crop"}`, http.StatusUnsupportedMediaType)
			return
		}
		if n == 5 && !again.Load() {
			broken.Add(1)
			http.Error(w, `{"error":"no vectors"}`, http.StatusInternalServerError)
			return
		}
		asked.Add(1)
		out := map[string]map[string]any{"vectors": {}, "ms": {}}
		for _, m := range strings.Split(r.URL.Query().Get("models"), ",") {
			out["vectors"][m], out["ms"][m] = vector(n, map[string]int{faces.Embedder: 128, "other": 16}[m]), 3
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()
	c := FaceCompare{Sample: "t", Faces: 20, Server: &faces.Compare{URL: srv.URL, HTTP: srv.Client()}, Wait: 1500 * time.Millisecond,
		Crop: func(_ context.Context, key string) ([]byte, error) {
			b, ok := crops[key]
			if !ok {
				return nil, errNoCrop
			}
			return b, nil
		}}
	if _, _, err := a.CompareFaces(ctx, c); err == nil || !strings.Contains(err.Error(), "no vectors") {
		t.Fatalf("a server that fails: %v", err)
	}
	if asked.Load() != 3 || broken.Load() < 2 {
		t.Fatalf("%d crops done, the failing one tried %d times", asked.Load(), broken.Load())
	}
	again.Store(true)
	c.People = [][]int64{{3, 5}}
	sm, r, err := a.CompareFaces(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if asked.Load() != 6 {
		t.Fatalf("%d crops asked for in all, want 6: none twice", asked.Load())
	}
	if sm.New || sm.Faces != 8 || r.Unreadable != 2 || r.Faces != 6 || r.Pictures.SetOn+r.Pictures.CheckedOn != 3 || len(r.Models) != 2 {
		t.Fatalf("sample %+v, comparison %+v", sm, r)
	}
	if m := r.Models[0]; m.Model != faces.Embedder || m.AsLive < 0.999 || m.Groups.Groups != 6 {
		t.Fatalf("today's model: %+v", m)
	}
	// A model left out isn't asked for, nor measured; what it has stays.
	models = append(models, "third", "third+mirror")
	c.Without = []string{"third"}
	if _, r, err = a.CompareFaces(ctx, c); err != nil || asked.Load() != 6 || len(r.Models) != 2 {
		t.Fatalf("without the third: %d asked for, %d measured (%v)", asked.Load(), len(r.Models), err)
	}
	c.Without = nil
	models = models[:2]
	// A server whose first model isn't today's is refused.
	c.Wait = 0
	models = slices.Clone(models)
	slices.Reverse(models)
	if _, _, err := a.CompareFaces(ctx, c); err == nil || !strings.Contains(err.Error(), "today's") {
		t.Fatalf("another first model: %v", err)
	}
}

func TestLeaveOut(t *testing.T) {
	models := []string{"today", "today+mirror", "poor", "poor+mirror", "good"}
	for _, c := range []struct {
		without []string
		want    string // the models left, or a word of the error
	}{
		{nil, "today today+mirror poor poor+mirror good"},
		{[]string{"poor"}, "today today+mirror good"},
		{[]string{"poor", "good"}, "today today+mirror"},
		{[]string{"today"}, "today's"},
		{[]string{"por"}, "no model"},
		{[]string{"poor+mirror"}, "no model"},
	} {
		got, err := leaveOut(models, c.without)
		if s := strings.Join(got, " "); s != c.want && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("without %v: %q (%v), want %q", c.without, s, err, c.want)
		}
	}
	if len(models) != 5 || models[2] != "poor" {
		t.Errorf("the server's list changed: %v", models)
	}
}

// TestBucketCrops: a crop that is gone is told from a bucket that fails.
func TestBucketCrops(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/here.jpg"):
			w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
			w.Header().Set("ETag", `"1"`)
			_, _ = w.Write([]byte("crop"))
		case strings.HasSuffix(r.URL.Path, "/gone.jpg"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`<Error><Code>NoSuchKey</Code></Error>`))
		default:
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<Error><Code>AccessDenied</Code></Error>`))
		}
	}))
	defer srv.Close()
	ctx := context.Background()
	c, err := s3x.Open(ctx, strings.TrimPrefix(srv.URL, "http://"), "a", "b", "us-east-1", false)
	if err != nil {
		t.Fatal(err)
	}
	crop := BucketCrops(c, "faces")
	if b, err := crop(ctx, "x/here.jpg"); err != nil || string(b) != "crop" {
		t.Errorf("here: %q %v", b, err)
	}
	if _, err := crop(ctx, "x/gone.jpg"); !errors.Is(err, errNoCrop) {
		t.Errorf("gone: %v", err)
	}
	if _, err := crop(ctx, "x/denied.jpg"); err == nil || errors.Is(err, errNoCrop) {
		t.Errorf("denied: %v", err)
	}
}

// TestAtOnce: every item is done, never more than n at the same time, and
// the first error ends it.
func TestAtOnce(t *testing.T) {
	ctx := context.Background()
	var running, most, done atomic.Int32
	items := make([]int, 50)
	if err := atOnce(ctx, 3, items, func(context.Context, int) error {
		now := running.Add(1)
		for m := most.Load(); now > m && !most.CompareAndSwap(m, now); m = most.Load() {
		}
		time.Sleep(time.Millisecond)
		running.Add(-1)
		done.Add(1)
		return nil
	}); err != nil || done.Load() != 50 || most.Load() != 3 {
		t.Fatalf("%v: %d done, %d at once", err, done.Load(), most.Load())
	}
	done.Store(0)
	bad := errors.New("bad")
	if err := atOnce(ctx, 0, items, func(context.Context, int) error {
		if done.Add(1) == 5 {
			return bad
		}
		return nil
	}); !errors.Is(err, bad) || done.Load() != 5 {
		t.Fatalf("%v after %d, want the fifth's error", err, done.Load())
	}
	gone, stop := context.WithCancel(ctx)
	stop()
	if err := atOnce(gone, 2, items, func(context.Context, int) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("stopped: %v", err)
	}
}
