package media_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/faces"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/media"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// finder stands in for the face server: n faces per image (face i the
// same person in every image), or err. sharp, when set, gives the faces'
// sharpness by call (1, 2...); widths are the images' as sent.
type finder struct {
	mu     sync.Mutex
	n      int
	err    error
	calls  int
	sharp  func(call int) float32
	widths []int
}

func (f *finder) Detect(_ context.Context, img []byte) (*faces.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if c, _, err := image.DecodeConfig(bytes.NewReader(img)); err == nil {
		f.widths = append(f.widths, c.Width)
	}
	if f.err != nil {
		return nil, f.err
	}
	sharp := float32(200)
	if f.sharp != nil {
		sharp = f.sharp(f.calls)
	}
	r := &faces.Result{Detector: faces.Detector, Embedder: faces.Embedder, Width: 100, Height: 100, Found: f.n + 1}
	r.Skipped.Small = 1
	for i := 0; i < f.n; i++ {
		v := make([]float32, faces.Dims)
		v[i%faces.Dims] = 1
		r.Faces = append(r.Faces, faces.Face{Box: [4]float32{10, 10, 50, 60}, Score: 0.9, Sharpness: sharp, Vector: v,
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

// fbFiles is facesSetup with a post of the Facebook page 9 stored, and a
// func that announces a file as fbs does (without a SHA-256, as those queued
// before 25 December 2026) and runs the worker once.
func fbFiles(t *testing.T, edit func(*config.Analysis)) (*store.Store, *finder, *crops, *counting, func() int, func(id, owner, source, kind, role string), func()) {
	t.Helper()
	st, w, f, c, objs, calls := facesSetup(t, 1, edit)
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour)
	post := &core.Item{ContentID: "fb:post:1", Platform: "facebook", Kind: core.KindPost, SourceID: "fb:account:9", AuthorID: "fb:account:9",
		AuthorKey: []byte("9"), AuthorIsSource: true, CreatedAt: at, ObservedAt: at, Text: "عرض جديد", Status: core.StatusVisible, Version: 1}
	if _, err := st.Ingest(ctx, []*core.Item{post}, w.P.Plan); err != nil {
		t.Fatal(err)
	}
	cnt := &counting{objects: objs}
	w.Objects = cnt
	once := func() {
		t.Helper()
		if _, err := w.Once(ctx); err != nil {
			t.Fatal(err)
		}
	}
	run := func(id, owner, source, kind, role string) {
		t.Helper()
		objs["b/"+id] = pngBytes(t, 100+len(objs), 100)
		j := &core.MediaJob{MediaID: id, OwnerContentID: owner, Platform: "facebook", SourceID: source, Kind: kind, Role: role, Bucket: "b", Key: id,
			AckFormat: core.AckFB, DeleteAfter: time.Now().Add(72 * time.Hour)}
		if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{j}, "analysis"); err != nil {
			t.Fatal(err)
		}
		once()
	}
	return st, f, c, cnt, calls, run, once
}

// TestWorkerFacesOfFacebookPictures: with faces on, a Facebook commenter's
// picture gets its face check, within the commenters' daily cap, and no paid
// description; the followed page's own gets both.
func TestWorkerFacesOfFacebookPictures(t *testing.T) {
	st, f, c, _, calls, run, _ := fbFiles(t, func(c *config.Analysis) { c.Faces.AvatarDailyCap = 5 })
	run("person", "fb:page:77", "fb:page:77", "profile_pic", "profile_picture")
	var slots int
	_ = st.DB.QueryRow(context.Background(), `SELECT coalesce(sum(checked), 0) FROM analysis.face_avatar_days`).Scan(&slots)
	if s, _, _ := jobState(t, st, "person"); s != "skipped" || calls() != 0 || f.count() != 1 || len(c.put) != 1 || slots != 1 {
		t.Fatalf("a commenter's picture: %s, %d vision calls, %d face calls, %d crops, %d slots: want skipped, 0, 1, 1, 1", s, calls(), f.count(), len(c.put), slots)
	}
	run("page", "fb:page:9", "fb:page:9", "profile_pic", "profile_picture")
	if s, _, _ := jobState(t, st, "page"); s != "done" || calls() != 1 || f.count() != 2 || slots != 1 {
		t.Fatalf("the page's own picture: %s, %d vision calls, %d face calls: want done, 1, 2", s, calls(), f.count())
	}
}

// TestWorkerAvatarHeldWithoutFaces: faces on in the settings but not set up
// (no bucket, say): a commenter's picture waits rather than being
// acknowledged, which would delete it unchecked. Near its deadline, or with
// faces off, it is acknowledged.
func TestWorkerAvatarHeldWithoutFaces(t *testing.T) {
	for _, tc := range []struct {
		name  string
		on    bool
		left  time.Duration
		state string
	}{{"on", true, 72 * time.Hour, "pending"}, {"on, near its deadline", true, 30 * time.Minute, "skipped"}, {"off", false, 72 * time.Hour, "skipped"}} {
		t.Run(tc.name, func(t *testing.T) {
			st, w, f, _, _, calls := facesSetup(t, 1, func(c *config.Analysis) { c.Faces.Enabled, c.Faces.AvatarDailyCap = tc.on, 5 })
			w.Faces, w.Crops = nil, nil
			ctx := context.Background()
			j := &core.MediaJob{MediaID: "person", OwnerContentID: "fb:page:77", Platform: "facebook", SourceID: "fb:page:77", Kind: "profile_pic",
				Role: "profile_picture", Bucket: "b", Key: "person", AckFormat: core.AckFB, DeleteAfter: time.Now().Add(tc.left)}
			if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{j}, "analysis"); err != nil {
				t.Fatal(err)
			}
			if _, err := w.Once(ctx); err != nil {
				t.Fatal(err)
			}
			if s, tries, later := jobState(t, st, "person"); s != tc.state || (s == "pending" && (tries != 0 || !later)) || f.count() != 0 || calls() != 0 {
				t.Fatalf("%s, %d tries, later %v, %d face calls, %d vision calls: want %s, 0 calls", s, tries, later, f.count(), calls(), tc.state)
			}
		})
	}
}

// TestWorkerFacesOnceWithoutSHA: a file queued without its SHA-256, with
// the budget spent, is fetched once for its faces. It then stays away longer
// than the usual ten minutes, so the others get their turn, but not past
// midnight; when it comes back, it isn't fetched again.
func TestWorkerFacesOnceWithoutSHA(t *testing.T) {
	st, f, _, cnt, calls, run, once := fbFiles(t, func(c *config.Analysis) { c.Budget.DailyUSD = 1 })
	ctx := context.Background()
	if _, err := st.DB.Exec(ctx, `INSERT INTO analysis.provider_requests (request_id, route, lane, provider, model, items, status, cost_usd)
		VALUES (gen_random_uuid(), 'comment', 'batch', 'fake', 'm', 1, 'done', 2)`); err != nil {
		t.Fatal(err)
	}
	hold := func() time.Duration {
		t.Helper()
		var at time.Time
		if err := st.DB.QueryRow(ctx, `SELECT not_before FROM analysis.media_jobs WHERE media_id = 'photo'`).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return time.Until(at)
	}
	run("photo", "fb:post:1", "fb:page:9", "photo", "")
	want := min(2*time.Hour, time.Until(st.DayStart(time.Now()).AddDate(0, 0, 1)))
	if h := hold(); h < want-time.Minute || h > want+time.Minute || cnt.fetches != 1 || f.count() != 1 || calls() != 0 {
		t.Fatalf("waiting for the budget: back in %v (want %v), %d fetches, %d face calls, %d vision calls: want 1, 1, 0", h, want, cnt.fetches, f.count(), calls())
	}
	if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET not_before = now() WHERE media_id = 'photo'`); err != nil {
		t.Fatal(err)
	}
	once()
	if s, tries, later := jobState(t, st, "photo"); s != "pending" || tries != 0 || !later || cnt.fetches != 1 || f.count() != 1 {
		t.Fatalf("back again: %s, %d tries, later %v, %d fetches, %d face calls: want pending, 0, later, no more of either", s, tries, later, cnt.fetches, f.count())
	}
}

// TestWorkerFacesHeldUntilTheHour: with the budget opening by the hour, a file
// whose faces are known comes back when the next hour opens.
func TestWorkerFacesHeldUntilTheHour(t *testing.T) {
	st, f, _, _, calls, run, _ := fbFiles(t, func(c *config.Analysis) {
		c.Budget.DailyUSD, c.Budget.Spread = 10, config.BudgetSpread{Enabled: true, LateFrom: 24 * time.Hour}
		r := c.Routes[core.RouteImage]
		r.DailyUSD = 1
		c.Routes[core.RouteImage] = r
	})
	ctx := context.Background()
	if _, err := st.DB.Exec(ctx, `INSERT INTO analysis.provider_requests (request_id, route, lane, provider, model, items, status, cost_usd)
		VALUES (gen_random_uuid(), 'image', 'realtime', 'fake', 'm', 1, 'done', 1)`); err != nil {
		t.Fatal(err)
	}
	run("photo", "fb:post:1", "fb:page:9", "photo", "")
	var at time.Time
	if err := st.DB.QueryRow(ctx, `SELECT not_before FROM analysis.media_jobs WHERE media_id = 'photo'`).Scan(&at); err != nil {
		t.Fatal(err)
	}
	if h := time.Until(at); h > time.Hour+time.Second || at.Sub(st.DayStart(at))%time.Hour > 5*time.Second || f.count() != 1 || calls() != 0 {
		t.Fatalf("back in %v at %v, %d face calls, %d vision calls: want the next full hour, 1, 0", h, at, f.count(), calls())
	}
}

// TestWorkerFacesUnavailableBeforeBudget: the face server down while a file
// waits for the budget: the file comes back for its faces in minutes, not
// after the budget's wait, without losing a try.
func TestWorkerFacesUnavailableBeforeBudget(t *testing.T) {
	st, f, _, _, calls, run, once := fbFiles(t, func(c *config.Analysis) { c.Budget.DailyUSD, c.Faces.RetryAfter = 1, 2*time.Minute })
	ctx := context.Background()
	if _, err := st.DB.Exec(ctx, `INSERT INTO analysis.provider_requests (request_id, route, lane, provider, model, items, status, cost_usd)
		VALUES (gen_random_uuid(), 'comment', 'batch', 'fake', 'm', 1, 'done', 2)`); err != nil {
		t.Fatal(err)
	}
	f.err = errors.New("connection refused")
	run("photo", "fb:post:1", "fb:page:9", "photo", "")
	var at time.Time
	if err := st.DB.QueryRow(ctx, `SELECT not_before FROM analysis.media_jobs WHERE media_id = 'photo'`).Scan(&at); err != nil {
		t.Fatal(err)
	}
	if s, tries, later := jobState(t, st, "photo"); s != "pending" || tries != 0 || !later || time.Until(at) > 3*time.Minute {
		t.Fatalf("the face server down: %s, %d tries, back in %v: want pending, 0, about 2 minutes", s, tries, time.Until(at))
	}
	f.err = nil
	if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET not_before = now() WHERE media_id = 'photo'`); err != nil {
		t.Fatal(err)
	}
	once()
	if n, err := st.FacesLinked(ctx, "photo"); err != nil || !n || calls() != 0 {
		t.Fatalf("the face server back: linked %v %v, %d vision calls: want its faces looked for, 0", n, err, calls())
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

// faceFile reads a file's face_files row: status, frames, found, kept,
// small, duplicate.
func faceFile(t *testing.T, st *store.Store, sha string) (status string, n [5]int) {
	t.Helper()
	if err := st.DB.QueryRow(context.Background(), `SELECT status, frames, found, kept, small, duplicate FROM analysis.face_files WHERE sha256 = $1`, sha).
		Scan(&status, &n[0], &n[1], &n[2], &n[3], &n[4]); err != nil {
		t.Fatal(err)
	}
	return status, n
}

func readVideo(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(testVideo(t))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestWorkerVideoFaces: a video's frames go to the face server at their
// own size (640 px: not enlarged to faces.frame_side), and the best face
// of each person is kept with its frame's time, the others counted as
// duplicates; the same file under another media ID is only linked; the
// server down sends a video back without losing a try; frames the server
// can't read leave the video kept as looked at (unreadable), and analysed.
func TestWorkerVideoFaces(t *testing.T) {
	st, w, f, c, objs, calls := facesSetup(t, 2, nil)
	ctx := context.Background()
	f.sharp = func(call int) float32 { return float32(30 * call) } // the third frame the sharpest
	b := readVideo(t)
	objs["b/v"], objs["b/v2"], objs["b/u"] = b, b, b
	v, v2, u := job("v", "video"), job("v2", "video"), job("u", "video")
	v.Sha256, v2.Sha256, u.Sha256 = sum(b), sum(b), strings.Repeat("cd", 32)
	if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{v}, "analysis"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if s, _, _ := jobState(t, st, "v"); s != "done" || calls() != 1 || f.count() != 3 {
		t.Fatalf("v %s: %d vision calls, %d face calls: want done, 1, 3 (media.video.max_frames)", s, calls(), f.count())
	}
	for _, wd := range f.widths {
		if wd != 640 {
			t.Fatalf("frames sent at %v px, want the video's own 640", f.widths)
		}
	}
	if s, n := faceFile(t, st, v.Sha256); s != store.FacesChecked || n != [5]int{3, 9, 2, 3, 4} {
		t.Fatalf("face_files %s %v: want checked, 3 frames, 9 found, 2 kept, 3 small, 4 duplicates", s, n)
	}
	rows, err := st.DB.Query(ctx, `SELECT frame_ms, idx, crop_key, quality FROM analysis.faces WHERE sha256 = $1 ORDER BY idx`, v.Sha256)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var ms *int64
		var idx int
		var key string
		var q float32
		if err := rows.Scan(&ms, &idx, &key, &q); err != nil {
			t.Fatal(err)
		}
		if ms == nil || *ms != 4000 || q < 0.80 || q > 0.82 {
			t.Fatalf("face %d at %v ms, quality %v: want the third frame's (4000 ms, 0.81)", idx, ms, q)
		}
		got = append(got, key)
	}
	rows.Close()
	if len(got) != 2 || got[0] != v.Sha256+"/f2-0.jpg" || got[1] != v.Sha256+"/f2-1.jpg" || len(c.put) != 2 {
		t.Fatalf("crops %v, %d written", got, len(c.put))
	}
	// The same file again: its vision result reused, its faces linked.
	if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{v2}, "analysis"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	var links int
	_ = st.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.face_media WHERE sha256 = $1`, v.Sha256).Scan(&links)
	if s, _, _ := jobState(t, st, "v2"); s != "done" || links != 2 || f.count() != 3 || calls() != 1 {
		t.Fatalf("v2 %s: %d links, %d face calls, %d vision calls: want done, 2, 3, 1", s, links, f.count(), calls())
	}
	// The server down: back to the queue, no try lost.
	f.err = errors.New("connection refused")
	if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{u}, "analysis"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if s, tries, later := jobState(t, st, "u"); s != "pending" || tries != 0 || !later || calls() != 1 {
		t.Fatalf("server down: %s, %d tries, later %v, %d vision calls", s, tries, later, calls())
	}
	// No frame readable: kept as looked at, and analysed.
	f.err = faces.ErrUnreadable
	if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET not_before = now()`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if s, _, _ := jobState(t, st, "u"); s != "done" || calls() != 2 {
		t.Fatalf("unreadable frames: %s, %d vision calls", s, calls())
	}
	if s, n := faceFile(t, st, u.Sha256); s != store.FacesUnreadable || n[0] != 0 {
		t.Fatalf("face_files %s %v: want unreadable, 0 frames", s, n)
	}
}

// TestWorkerVideoFacesEveryFrame: with faces.video_dedupe off, every
// frame's faces are kept, each with its frame's time.
func TestWorkerVideoFacesEveryFrame(t *testing.T) {
	st, w, _, c, objs, _ := facesSetup(t, 2, func(c *config.Analysis) { c.Faces.VideoDedupe = false })
	ctx := context.Background()
	b := readVideo(t)
	objs["b/v"] = b
	if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{job("v", "video")}, "analysis"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	sha := sum(b) // no SHA-256 announced: the file's own
	if s, n := faceFile(t, st, sha); s != store.FacesChecked || n[2] != 6 || n[4] != 0 {
		t.Fatalf("face_files %s %v: want 6 kept, no duplicates", s, n)
	}
	var times []int64
	if err := st.DB.QueryRow(ctx, `SELECT array_agg(DISTINCT frame_ms ORDER BY frame_ms) FROM analysis.faces WHERE sha256 = $1`, sha).Scan(&times); err != nil {
		t.Fatal(err)
	}
	if len(times) != 3 || times[0] != 0 || times[1] != 2000 || times[2] != 4000 || len(c.put) != 6 {
		t.Fatalf("frame times %v, %d crops: want 0, 2000, 4000 and 6", times, len(c.put))
	}
}

// TestWorkerVideoFacesBeforeBudget: with the vision budget spent, a
// video's frames are taken for its faces alone, and it goes back to wait
// for the budget without losing a try.
func TestWorkerVideoFacesBeforeBudget(t *testing.T) {
	st, w, f, _, objs, calls := facesSetup(t, 1, func(c *config.Analysis) { c.Budget.DailyUSD = 1 })
	ctx := context.Background()
	b := readVideo(t)
	objs["b/v"] = b
	j := job("v", "video")
	j.Sha256 = sum(b)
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
	if s, tries, later := jobState(t, st, "v"); s != "pending" || tries != 0 || !later || calls() != 0 || f.count() != 3 {
		t.Fatalf("budget spent: %s, %d tries, later %v, %d vision calls, %d face calls: want pending, 0, later, 0, 3", s, tries, later, calls(), f.count())
	}
	if s, n := faceFile(t, st, j.Sha256); s != store.FacesChecked || n[2] != 1 || n[4] != 2 {
		t.Fatalf("face_files %s %v: want 1 kept, 2 duplicates", s, n)
	}
}

// TestWorkerFacesOfCommenterAvatar (the owner's D-097): a profile picture
// of an account that isn't monitored has its faces looked for, gets no
// vision call and is acknowledged SKIPPED, policy:not_monitored, as
// before; its banner is skipped untouched. faces.avatar_daily_cap (2
// here) counts the pictures sent: one the server can't take gives its
// slot back and comes back later, one looked at before uses none, one
// over the cap waits for the next day, and near its deadline goes on
// without its faces.
func TestWorkerFacesOfCommenterAvatar(t *testing.T) {
	st, w, f, c, objs, calls := facesSetup(t, 1, func(c *config.Analysis) { c.Faces.AvatarDailyCap = 2 })
	ctx := context.Background()
	ids := []string{"av", "bn", "av2", "av3", "av4", "av5"}
	jobs := map[string]*core.MediaJob{}
	for i, id := range ids {
		role := "profile_picture"
		if id == "bn" {
			role = "banner"
		}
		j := contractJob(id, role, "", 72*time.Hour)
		j.OwnerContentID, j.SourceID = "tt:account:2", "tt:account:2"
		objs["b/"+id] = pngBytes(t, 200+i, 200)
		jobs[id] = j
	}
	objs["b/av3"] = objs["b/av"] // the same picture as av
	jobs["av"].Sha256, jobs["av3"].Sha256 = sum(objs["b/av"]), sum(objs["b/av"])
	run := func(id string) {
		t.Helper()
		if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{jobs[id]}, "analysis"); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Once(ctx); err != nil {
			t.Fatal(err)
		}
	}
	skipped := func(id string) {
		t.Helper()
		var state, reason string
		if err := st.DB.QueryRow(ctx, `SELECT state, coalesce(last_error, '') FROM analysis.media_jobs WHERE media_id = $1`, id).Scan(&state, &reason); err != nil {
			t.Fatal(err)
		}
		if state != "skipped" || reason != "policy:not_monitored" {
			t.Fatalf("%s: %s (%q), want skipped, policy:not_monitored", id, state, reason)
		}
	}
	waiting := func(id string) {
		t.Helper()
		if s, tries, later := jobState(t, st, id); s != "pending" || tries != 0 || !later {
			t.Fatalf("%s: %s, %d tries, later %v: want pending, no try, later", id, s, tries, later)
		}
	}
	slots := func() int {
		t.Helper()
		var n int
		_ = st.DB.QueryRow(ctx, `SELECT coalesce(sum(checked), 0) FROM analysis.face_avatar_days`).Scan(&n)
		return n
	}
	run("av")
	run("bn")
	skipped("av")
	skipped("bn")
	if calls() != 0 || f.count() != 1 || len(c.put) != 1 || slots() != 1 {
		t.Fatalf("%d vision calls, %d face calls, %d crops, %d slots: want 0, 1 (the avatar only), 1, 1", calls(), f.count(), len(c.put), slots())
	}
	var src string
	if err := st.DB.QueryRow(ctx, `SELECT coalesce(source_id, '') FROM analysis.face_media WHERE media_id = 'av'`).Scan(&src); err != nil || src != "tt:account:2" {
		t.Fatalf("avatar linked to %q (%v), want the commenter's account", src, err)
	}
	// The server down: back to the queue, its slot given back.
	f.err = errors.New("connection refused")
	run("av2")
	waiting("av2")
	f.err = nil
	// The same picture as av: linked, no slot used, no call.
	run("av3")
	skipped("av3")
	if f.count() != 2 || slots() != 1 {
		t.Fatalf("%d face calls, %d slots: want 2 (av, av2 failed), 1", f.count(), slots())
	}
	// The second slot, then the cap.
	run("av4")
	skipped("av4")
	run("av5")
	waiting("av5")
	if f.count() != 3 || slots() != 2 {
		t.Fatalf("%d face calls, %d slots: want 3, 2", f.count(), slots())
	}
	if ok, _ := st.FacesChecked(ctx, sum(objs["b/av5"])); ok {
		t.Fatal("a picture over the cap was looked at")
	}
	// Over the cap near its deadline: on without its faces.
	if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET not_before = now(), delete_after = now() + interval '1 hour' WHERE media_id = 'av5'`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	skipped("av5")
	if f.count() != 3 {
		t.Fatalf("%d face calls, want no more", f.count())
	}
}
