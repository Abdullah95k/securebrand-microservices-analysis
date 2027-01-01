package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// A media pod that starts while the storage is down waits for it: started
// without the crops' bucket, it would read every file without its faces until
// its next restart. A bucket that isn't there is an answer, and so is no.
func TestBucketThere(t *testing.T) {
	var asked atomic.Int64
	var answer atomic.Int64
	answer.Store(http.StatusOK)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if asked.Add(1) <= 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(int(answer.Load()))
	}))
	defer srv.Close()
	c, err := minio.New(strings.TrimPrefix(srv.URL, "http://"), &minio.Options{Creds: credentials.NewStaticV4("a", "b", ""), Region: "r", MaxRetries: 1})
	if err != nil {
		t.Fatal(err)
	}
	a := &App{S3: c}
	defer func(d time.Duration) { bucketAgain = d }(bucketAgain)
	bucketAgain = time.Millisecond
	ctx := context.Background()
	// Beside other roles it doesn't wait: they go on without faces.
	if ok, err := a.bucketThere(ctx, "crops", false); ok || err == nil || asked.Load() != 1 {
		t.Fatalf("%v, %v after %d requests; want an error after one", ok, err, asked.Load())
	}
	if ok, err := a.bucketThere(ctx, "crops", true); !ok || err != nil || asked.Load() != 4 {
		t.Fatalf("%v, %v after %d requests; want it there after 4", ok, err, asked.Load())
	}
	answer.Store(http.StatusNotFound)
	if ok, err := a.bucketThere(ctx, "crops", true); ok || err != nil {
		t.Fatalf("%v, %v; want a bucket that isn't there", ok, err)
	}
	answer.Store(http.StatusForbidden)
	if ok, err := a.bucketThere(ctx, "crops", true); ok || err == nil {
		t.Fatalf("%v, %v; want a refusal, not a wait", ok, err)
	}
	// Told to stop, it stops waiting.
	asked.Store(-1000)
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := a.bucketThere(stopped, "crops", true); err == nil {
		t.Fatal("went on after it was told to stop")
	}
}
