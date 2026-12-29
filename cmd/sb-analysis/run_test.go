package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
)

// A start that waits for a table is alive and not ready (29 Dec 2026: the
// liveness probe ended such a start every minute, for 17 minutes); it is
// ready once it is through, and a pod whose roles are off stays up.
func TestAWaitingStartIsAlive(t *testing.T) {
	db := testenv.Postgres(t)
	ctx := context.Background()
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, []byte(fmt.Sprintf("postgres: {dsn: %q}\nhttp: {ops_addr: %q}\nanalysis: {media: {enabled: false}}\n",
		db.Config().ConnString(), addr)), 0o600); err != nil {
		t.Fatal(err)
	}
	busy, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Rollback(ctx) }()
	if _, err := busy.Exec(ctx, `LOCK TABLE analysis.entities IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- runService([]string{"--config", cfg, "--roles", "media", "--migrate=false"}) }()
	get := func(path string) int {
		r, err := http.Get("http://" + addr + path)
		if err != nil {
			return 0
		}
		_ = r.Body.Close()
		return r.StatusCode
	}
	until := func(path string, want int) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); get(path) != want; time.Sleep(50 * time.Millisecond) {
			select {
			case err := <-ended:
				t.Fatalf("ended: %v", err)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %d, want %d", path, get(path), want)
			}
		}
	}
	until("/healthz", http.StatusOK)
	time.Sleep(300 * time.Millisecond)
	if live, ready := get("/healthz"), get("/readyz"); live != http.StatusOK || ready != http.StatusServiceUnavailable {
		t.Fatalf("waiting: healthz %d, readyz %d, want 200 and 503", live, ready)
	}
	if err := busy.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	until("/readyz", http.StatusOK)
	time.Sleep(300 * time.Millisecond)
	until("/healthz", http.StatusOK)
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("doesn't end on SIGTERM")
	}
}
