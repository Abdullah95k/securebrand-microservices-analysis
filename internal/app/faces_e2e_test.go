package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"
	mediav1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/media/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/faces"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// bucket is a stand-in faces bucket.
type bucket struct {
	mu   sync.Mutex
	objs map[string][]byte
}

func (b *bucket) Put(_ context.Context, key string, jpeg []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.objs[key] = jpeg
	return nil
}

func (b *bucket) Delete(_ context.Context, key string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.objs, key)
	return nil
}

func (b *bucket) has(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.objs[key]
	return ok
}

// TestFacesEndToEnd: with faces on (a stand-in face server over HTTP, a
// stand-in bucket), the media role sends a post's image to the server with
// the settings, keeps the face found with its crop and links the media;
// then the image is analysed as before.
func TestFacesEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	e := newE2E(t, ctx, []string{"content"})
	a := e.app
	if err := a.Store.EnsureFaces(ctx); errors.Is(err, store.ErrNoVector) {
		t.Skipf("no pgvector in the test database: %v", err)
	}
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/faces" || r.URL.Query().Get("min_face_px") != "40" {
			http.Error(w, "unexpected request "+r.URL.String(), http.StatusBadRequest)
			return
		}
		if b, _ := io.ReadAll(r.Body); len(b) == 0 {
			http.Error(w, "no image", http.StatusBadRequest)
			return
		}
		requests.Add(1)
		v := make([]float32, faces.Dims)
		v[3] = 1
		res := faces.Result{Detector: faces.Detector, Embedder: faces.Embedder, Width: 64, Height: 48, Found: 1,
			Faces: []faces.Face{{Box: [4]float32{8, 4, 30, 36}, Score: 0.95, Sharpness: 300, Vector: v, Crop: []byte{0xFF, 0xD8, 0xFF, 0xE0}}}}
		_ = json.NewEncoder(w).Encode(res)
	}))
	defer srv.Close()
	e.cfg.Analysis.Faces.Enabled, e.cfg.Analysis.Faces.URL = true, srv.URL
	crops := &bucket{objs: map[string][]byte{}}
	a.Crops = crops
	img := pngFile(t)
	a.Objects = files{"media/fb/1.png": img}
	sha := "f1" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcd"

	pf := fakePlatform{t: t, prod: e.prod}
	now := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	pf.send(ctx, topics.ContentPost, "fb:post:1", &contentv1.Post{Envelope: envelope("post", "fb:post:1", "1", now, now.UnixMicro()),
		AccountId: "fb:account:9", Text: &contentv1.Text{Text: "صورة", PlatformLanguage: "ar"},
		Status: &contentv1.Status{Availability: contentv1.Availability_AVAILABILITY_VISIBLE}, PublishedAt: published(now)})
	pf.send(ctx, topics.ContentMediaReady, "fb:media:1", &mediav1.MediaReady{EventId: "evt-media-1", Platform: "fb", MediaId: "fb:media:1",
		OwnerId: "fb:post:1", OwnerKind: "post", AccountId: "fb:account:9", Type: contentv1.MediaType_MEDIA_TYPE_IMAGE,
		Role:     contentv1.MediaRole_MEDIA_ROLE_CONTENT,
		Object:   &mediav1.StorageObject{Bucket: "media", Key: "fb/1.png", SizeBytes: int64(len(img)), Sha256: sha},
		StoredAt: timestamppb.New(now), DeleteAfter: timestamppb.New(now.Add(72 * time.Hour)),
		RequiredConsumers: []string{store.ContractConsumer}, Attempt: 1})

	stop := e.run(t, ctx, "ingest", "pipeline", "media")
	defer stop()
	waitFor(t, ctx, func() bool {
		return count(t, a, `SELECT count(*) FROM analysis.media_jobs WHERE media_id = 'fb:media:1' AND state = 'done'`) == 1
	})
	if requests.Load() != 1 {
		t.Fatalf("face server asked %d times, want once", requests.Load())
	}
	if n := count(t, a, `SELECT count(*) FROM analysis.faces f JOIN analysis.face_media m USING (sha256)
		WHERE m.media_id = 'fb:media:1' AND m.owner_content_id = 'fb:post:1' AND f.sha256 = '`+sha+`' AND f.crop_key = '`+sha+`/0.jpg'`); n != 1 {
		t.Fatalf("faces kept and linked: %d, want 1", n)
	}
	if !crops.has(sha + "/0.jpg") {
		t.Fatal("crop not in the bucket")
	}
	if n := count(t, a, `SELECT count(*) FROM analysis.media_analyses WHERE media_id = 'fb:media:1'`); n != 1 {
		t.Fatal("image not analysed after its faces")
	}
}
