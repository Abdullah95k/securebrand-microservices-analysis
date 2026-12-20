package media_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/faces"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/media"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// finder stands in for the face server: n faces per image, or err.
type finder struct {
	mu    sync.Mutex
	n     int
	err   error
	calls int
}

func (f *finder) Detect(_ context.Context, img []byte) (*faces.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	r := &faces.Result{Detector: faces.Detector, Embedder: faces.Embedder, Width: 100, Height: 100, Found: f.n + 1}
	r.Skipped.Small = 1
	for i := 0; i < f.n; i++ {
		v := make([]float32, faces.Dims)
		v[i%faces.Dims] = 1
		r.Faces = append(r.Faces, faces.Face{Box: [4]float32{10, 10, 50, 60}, Score: 0.9, Sharpness: 200, Vector: v,
			Crop: []byte{0xFF, 0xD8, 0xFF, byte(i)}})
	}
	return r, nil
}

func (f *finder) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// crops stands in for the faces bucket.
type crops struct {
	mu      sync.Mutex
	put     map[string][]byte
	deleted []string
	failPut error
	failDel map[string]bool
}

func (c *crops) Put(_ context.Context, key string, b []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failPut != nil {
		return c.failPut
	}
	if c.put == nil {
		c.put = map[string][]byte{}
	}
	c.put[key] = b
	return nil
}

func (c *crops) Delete(_ context.Context, key string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failDel[key] {
		return errors.New("bucket down")
	}
	c.deleted = append(c.deleted, key)
	return nil
}

// facesSetup is setupWith plus faces: analysis.faces in Postgres (a skip
// without pgvector), a stand-in server with n faces per image, and a
// stand-in bucket.
func facesSetup(t *testing.T, n int, edit func(*config.Analysis)) (*store.Store, *media.Worker, *finder, *crops, objects, func() int) {
	t.Helper()
	st, w, fp, objs := setupWith(t, edit)
	if err := st.EnsureFaces(context.Background()); errors.Is(err, store.ErrNoVector) {
		t.Skipf("no pgvector in the test database: %v", err)
	} else if err != nil {
		t.Fatal(err)
	}
	f, c := &finder{n: n}, &crops{}
	w.Faces, w.Crops = f, c
	return st, w, f, c, objs, fp.Calls
}

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func jobState(t *testing.T, st *store.Store, id string) (state string, tries int, later bool) {
	t.Helper()
	if err := st.DB.QueryRow(context.Background(), `SELECT state, tries, coalesce(not_before > now(), false) FROM analysis.media_jobs WHERE media_id = $1`, id).
		Scan(&state, &tries, &later); err != nil {
		t.Fatal(err)
	}
	return state, tries, later
}

// TestWorkerFaces: an analysed image's faces are kept with their crops,
// linked to the media; the same file under another media ID (its vision
// result reused) is only linked, not sent again; a file without an
// announced SHA-256 is keyed by its bytes'; one the server can't read is
// kept as looked at, and still analysed.
func TestWorkerFaces(t *testing.T) {
	st, w, f, c, objs, calls := facesSetup(t, 2, nil)
	ctx := context.Background()
	imgA, imgC := pngBytes(t, 120, 100), pngBytes(t, 130, 100)
	objs["b/a"], objs["b/b"], objs["b/c"] = imgA, imgA, imgC
	shaA := sum(imgA)
	a, b := job("a", "photo"), job("b", "photo")
	// Announced in capitals: faces are keyed by the lower-case hex.
	a.Sha256, b.Sha256 = strings.ToUpper(shaA), strings.ToUpper(shaA)
	for _, j := range []*core.MediaJob{a, b, job("c", "photo")} {
		if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{j}, "analysis"); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Once(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"a", "b", "c"} {
		if s, _, _ := jobState(t, st, id); s != "done" {
			t.Fatalf("%s: %s, want done", id, s)
		}
	}
	if f.count() != 2 || calls() != 2 {
		t.Fatalf("face server %d calls, vision %d: want 2 each (b reuses a)", f.count(), calls())
	}
	var n int
	_ = st.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.faces WHERE sha256 = $1`, shaA).Scan(&n)
	if n != 2 {
		t.Fatalf("a's faces %d, want 2", n)
	}
	_ = st.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.face_media WHERE sha256 = $1 AND media_id IN ('a', 'b')
		AND owner_content_id = 'fb:post:1' AND source_id = 'fb:page:1' AND kind = 'photo'`, shaA).Scan(&n)
	if n != 2 {
		t.Fatalf("a's file linked to %d media, want a and b", n)
	}
	_ = st.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.face_media WHERE sha256 = $1 AND media_id = 'c'`, sum(imgC)).Scan(&n)
	if n != 1 {
		t.Fatal("c's faces not keyed by its bytes' SHA-256")
	}
	if _, ok := c.put[shaA+"/1.jpg"]; !ok || len(c.put) != 4 {
		t.Fatalf("crops %d, want 4 (a's %s/0.jpg and /1.jpg, and c's)", len(c.put), shaA)
	}
	var key string
	var quality float32
	_ = st.DB.QueryRow(ctx, `SELECT crop_key, quality FROM analysis.faces WHERE sha256 = $1 AND idx = 0`, shaA).Scan(&key, &quality)
	if key != shaA+"/0.jpg" || quality <= 0 {
		t.Fatalf("crop key %q quality %v", key, quality)
	}

	// The server can't read the next file: kept as looked at, analysed.
	f.err = faces.ErrUnreadable
	objs["b/d"] = pngBytes(t, 140, 100)
	if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{job("d", "photo")}, "analysis"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	var status string
	_ = st.DB.QueryRow(ctx, `SELECT status FROM analysis.face_files WHERE sha256 = $1`, sum(objs["b/d"])).Scan(&status)
	if s, _, _ := jobState(t, st, "d"); s != "done" || status != store.FacesUnreadable {
		t.Fatalf("unreadable: job %s, file %q", s, status)
	}
	// One it refuses: nothing kept, analysed.
	f.err = faces.ErrRefused
	objs["b/e"] = pngBytes(t, 150, 100)
	if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{job("e", "photo")}, "analysis"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if s, _, _ := jobState(t, st, "e"); s != "done" {
		t.Fatalf("refused: job %s", s)
	}
	if ok, _ := st.FacesChecked(ctx, sum(objs["b/e"])); ok {
		t.Fatal("a refused file kept as looked at")
	}
}

// TestWorkerFacesUnavailable: with the face server failing (or the crops'
// bucket), a file goes back to the queue without losing a try and without
// its vision call; near its deadline it is analysed without its faces.
func TestWorkerFacesUnavailable(t *testing.T) {
	st, w, f, c, objs, calls := facesSetup(t, 1, nil)
	ctx := context.Background()
	f.err = errors.New("connection refused")
	objs["b/img"] = pngBytes(t, 100, 100)
	if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{job("img", "photo")}, "analysis"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if s, tries, later := jobState(t, st, "img"); s != "pending" || tries != 0 || !later || calls() != 0 {
		t.Fatalf("server down: %s, %d tries, later %v, %d vision calls: want pending, no try, later, none", s, tries, later, calls())
	}
	// The bucket failing instead.
	f.err, c.failPut = nil, errors.New("bucket down")
	if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET not_before = now()`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if s, tries, _ := jobState(t, st, "img"); s != "pending" || tries != 0 || calls() != 0 {
		t.Fatalf("bucket down: %s, %d tries, %d vision calls", s, tries, calls())
	}
	if ok, _ := st.FacesChecked(ctx, sum(objs["b/img"])); ok {
		t.Fatal("faces kept without their crops")
	}
	// Near its deadline: analysed without its faces.
	f.err = errors.New("connection refused")
	if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET not_before = now(), delete_after = now() + interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if s, _, _ := jobState(t, st, "img"); s != "done" || calls() != 1 {
		t.Fatalf("near its deadline: %s, %d vision calls", s, calls())
	}
}

// TestWorkerFacesBeforeBudget: with the vision budget spent, a file is
// fetched for its faces alone and goes back to wait for the budget (no
// try counted); when it comes back, its faces are known by its SHA-256
// and it isn't fetched for them again.
func TestWorkerFacesBeforeBudget(t *testing.T) {
	st, w, f, _, objs, calls := facesSetup(t, 1, func(c *config.Analysis) { c.Budget.DailyUSD = 1 })
	ctx := context.Background()
	objs["b/img"] = pngBytes(t, 100, 100)
	cnt := &counting{objects: objs}
	w.Objects = cnt
	j := job("img", "photo")
	j.Sha256 = sum(objs["b/img"])
	if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{j}, "analysis"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(ctx, `INSERT INTO analysis.provider_requests (request_id, route, lane, provider, model, items, status, cost_usd)
		VALUES (gen_random_uuid(), 'comment', 'batch', 'fake', 'm', 1, 'done', 2)`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if s, tries, later := jobState(t, st, "img"); s != "pending" || tries != 0 || !later {
		t.Fatalf("budget spent: %s, %d tries, later %v", s, tries, later)
	}
	if cnt.fetches != 1 || f.count() != 1 || calls() != 0 {
		t.Fatalf("budget spent: %d fetches, %d face calls, %d vision calls: want 1, 1, 0", cnt.fetches, f.count(), calls())
	}
	if ok, _ := st.FacesChecked(ctx, j.Sha256); !ok {
		t.Fatal("faces not kept while the file waits for the budget")
	}
	if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET not_before = now()`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if cnt.fetches != 1 || f.count() != 1 {
		t.Fatalf("back again: %d fetches, %d face calls: want no more", cnt.fetches, f.count())
	}
}

// TestDeleteCrops: crops an erasure queued are deleted from the bucket; a
// failure stays queued for later.
func TestDeleteCrops(t *testing.T) {
	st, _, _, c, _, _ := facesSetup(t, 0, nil)
	ctx := context.Background()
	if _, err := st.DB.Exec(ctx, `INSERT INTO analysis.face_crop_deletes (crop_key) VALUES ('x/0.jpg'), ('x/1.jpg'), ('y/0.jpg')`); err != nil {
		t.Fatal(err)
	}
	c.failDel = map[string]bool{"y/0.jpg": true}
	n, err := media.DeleteCrops(ctx, st, c, 10)
	if err != nil || n != 2 || len(c.deleted) != 2 {
		t.Fatalf("deleted %d (%v) %v", n, c.deleted, err)
	}
	left, _ := st.FaceCropDeletes(ctx, 10)
	if len(left) != 1 || left[0] != "y/0.jpg" {
		t.Fatalf("left %v", left)
	}
	var tries int
	_ = st.DB.QueryRow(ctx, `SELECT tries FROM analysis.face_crop_deletes WHERE crop_key = 'y/0.jpg'`).Scan(&tries)
	if tries != 1 {
		t.Fatalf("tries %d", tries)
	}
}

// TestWorkerFacesOfReusedFile: a file analysed before faces were on, seen
// again under another media ID: its vision result is reused, and the file
// is fetched for its faces alone.
func TestWorkerFacesOfReusedFile(t *testing.T) {
	st, w, f, c, objs, calls := facesSetup(t, 1, nil)
	ctx := context.Background()
	img := pngBytes(t, 100, 100)
	objs["b/p"], objs["b/q"] = img, img
	p, q := job("p", "photo"), job("q", "photo")
	p.Sha256, q.Sha256 = sum(img), sum(img)
	finder, bucket := w.Faces, w.Crops
	w.Faces, w.Crops = nil, nil // faces off
	if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{p}, "analysis"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	w.Faces, w.Crops = finder, bucket // faces on
	if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{q}, "analysis"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if s, _, _ := jobState(t, st, "q"); s != "done" || calls() != 1 || f.count() != 1 || len(c.put) != 1 {
		t.Fatalf("q %s: %d vision calls, %d face calls, %d crops: want done, 1, 1, 1", s, calls(), f.count(), len(c.put))
	}
	var n int
	_ = st.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.face_media WHERE sha256 = $1`, p.Sha256).Scan(&n)
	if n != 1 {
		t.Fatalf("file linked to %d media, want q only (p was analysed with faces off)", n)
	}
}
