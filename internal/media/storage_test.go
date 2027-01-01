package media_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/media"
)

// broken is an object store whose files can't be fetched while down says so.
type broken struct {
	objects
	down func(key string) bool
}

func (b broken) Fetch(ctx context.Context, bucket, key string, max int64, dst io.Writer) (int64, error) {
	if b.down(key) {
		return 0, fmt.Errorf("%w: connection refused", media.ErrStorage)
	}
	return b.objects.Fetch(ctx, bucket, key, max, dst)
}

// While the storage answers for no file, none loses a try, however long it
// takes, and the queue isn't worked through for nothing. Once it answers, the
// files are read. (1 Jan 2027, before the storage was switched off for half
// an hour: each file would have used its five tries in 15 minutes.)
func TestWorkerStorageDown(t *testing.T) {
	st, w, fp, objs := setup(t)
	ctx := context.Background()
	down := true
	w.Objects = broken{objs, func(string) bool { return down }}
	objs["b/one"], objs["b/two"] = pngBytes(t, 100, 100), pngBytes(t, 101, 100)
	if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{job("one", "photo"), job("two", "photo")}, "analysis"); err != nil {
		t.Fatal(err)
	}
	due := func() {
		t.Helper()
		if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET not_before = now()`); err != nil {
			t.Fatal(err)
		}
	}
	for range w.Cfg.MaxTries + 2 {
		due()
		w.NoStoragePause()
		if n, err := w.Once(ctx); n != 1 || err != nil {
			t.Fatalf("%d files claimed (%v), want one trial", n, err)
		}
		// The next one isn't even tried until the pause is over.
		if n, err := w.Once(ctx); n != 0 || err != nil || !w.StoragePaused() {
			t.Fatalf("%d files claimed during the pause (%v)", n, err)
		}
	}
	for _, id := range []string{"one", "two"} {
		if s, tries, _ := jobState(t, st, id); s != "pending" || tries != 0 {
			t.Fatalf("%s: %s after %d tries, want pending without one", id, s, tries)
		}
	}
	if n := len(acks(t, st)); n != 0 {
		t.Fatalf("%d files acknowledged while the storage was down", n)
	}
	down = false
	due()
	w.NoStoragePause()
	for range 2 {
		if n, err := w.Once(ctx); n != 1 || err != nil {
			t.Fatalf("%d files claimed (%v) once the storage answers", n, err)
		}
	}
	if n := len(acks(t, st)); n != 2 || fp.Calls() != 2 {
		t.Fatalf("%d files acknowledged, %d vision calls: want 2 and 2", n, fp.Calls())
	}
}

// One file that the storage can't give, while it answers for the others,
// loses its tries as before: otherwise it would come back until its deadline.
func TestWorkerStorageOneFileBroken(t *testing.T) {
	st, w, _, objs := setup(t)
	ctx := context.Background()
	w.Objects = broken{objs, func(key string) bool { return key == "bad" }}
	objs["b/good"] = pngBytes(t, 100, 100)
	for _, id := range []string{"good", "bad"} {
		if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{job(id, "photo")}, "analysis"); err != nil {
			t.Fatal(err)
		}
		if n, err := w.Once(ctx); n != 1 || err != nil {
			t.Fatalf("%s: %d files claimed (%v)", id, n, err)
		}
	}
	if s, tries, later := jobState(t, st, "bad"); s != "pending" || tries != 1 || !later || w.StoragePaused() {
		t.Fatalf("bad: %s, %d tries, later %v, paused %v: want pending, one try, later, no pause", s, tries, later, w.StoragePaused())
	}
}

// A commenter's profile picture that can't be fetched waits: acknowledged,
// its collector would delete it with its faces never looked for.
func TestWorkerStorageDownCommenterPicture(t *testing.T) {
	st, w, f, _, objs, calls := facesSetup(t, 1, func(c *config.Analysis) { c.Faces.AvatarDailyCap = 1 })
	ctx := context.Background()
	down := true
	w.Objects = broken{objs, func(string) bool { return down }}
	j := contractJob("av", "profile_picture", "", 72*time.Hour)
	j.OwnerContentID, j.SourceID = "tt:account:2", "tt:account:2"
	objs["b/av"] = pngBytes(t, 200, 200)
	if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{j}, "analysis"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if s, tries, later := jobState(t, st, "av"); s != "pending" || tries != 0 || !later || f.count() != 0 {
		t.Fatalf("%s, %d tries, later %v, %d face calls: want pending, no try, later, none", s, tries, later, f.count())
	}
	down = false
	w.NoStoragePause()
	if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET not_before = now()`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	// Its place among the day's pictures (one here) was given back.
	if s, _, _ := jobState(t, st, "av"); s != "skipped" || f.count() != 1 || calls() != 0 {
		t.Fatalf("%s, %d face calls, %d vision calls: want skipped, 1, 0", s, f.count(), calls())
	}
}

// What the S3 client says, sorted: gone, this file's trouble, the storage's,
// or ours in writing what was read.
func TestMinioObjectsErrors(t *testing.T) {
	var status atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch s := int(status.Load()); s {
		case http.StatusOK:
			rw.Header().Set("Last-Modified", time.Unix(1_700_000_000, 0).UTC().Format(http.TimeFormat))
			rw.Header().Set("ETag", `"x"`)
			_, _ = io.WriteString(rw, "a picture")
		case http.StatusPartialContent: // cut off in the middle
			rw.Header().Set("Last-Modified", time.Unix(1_700_000_000, 0).UTC().Format(http.TimeFormat))
			rw.Header().Set("Content-Length", "1000")
			_, _ = io.WriteString(rw, "a pic")
			if f, ok := rw.(http.Flusher); ok {
				f.Flush()
			}
			panic(http.ErrAbortHandler)
		default:
			code := map[int]string{404: "NoSuchKey", 403: "AccessDenied", 500: "InternalError", 503: "SlowDown"}[s]
			rw.Header().Set("Content-Type", "application/xml")
			rw.WriteHeader(s)
			_, _ = fmt.Fprintf(rw, "<Error><Code>%s</Code><Message>%s</Message></Error>", code, code)
		}
	}))
	defer srv.Close()
	client := func(addr string) media.MinioObjects {
		c, err := minio.New(addr, &minio.Options{Creds: credentials.NewStaticV4("a", "b", ""), Region: "r", MaxRetries: 1})
		if err != nil {
			t.Fatal(err)
		}
		return media.MinioObjects{Client: c}
	}
	up := client(strings.TrimPrefix(srv.URL, "http://"))
	get := func(m media.MinioObjects, dst io.Writer) error {
		_, err := m.Fetch(context.Background(), "files", "k", 100, dst)
		return err
	}
	for _, tc := range []struct {
		status        int
		gone, storage bool
	}{{404, true, false}, {403, false, false}, {500, false, true}, {503, false, true}, {206, false, true}} {
		status.Store(int64(tc.status))
		err := get(up, io.Discard)
		if err == nil || errors.Is(err, media.ErrGone) != tc.gone || errors.Is(err, media.ErrStorage) != tc.storage {
			t.Errorf("HTTP %d: %v; want gone %v, storage %v", tc.status, err, tc.gone, tc.storage)
		}
	}
	status.Store(200)
	var got bytes.Buffer
	if err := get(up, &got); err != nil || got.String() != "a picture" {
		t.Errorf("read %q, %v", got.String(), err)
	}
	if err := get(up, full{}); err == nil || errors.Is(err, media.ErrStorage) {
		t.Errorf("a full disk: %v, want an error that isn't the storage's", err)
	}
	srv.Close()
	if err := get(up, io.Discard); !errors.Is(err, media.ErrStorage) {
		t.Errorf("switched off: %v, want the storage's", err)
	}
}

// full is a disk without room.
type full struct{}

func (full) Write([]byte) (int, error) { return 0, errors.New("no space left on device") }
