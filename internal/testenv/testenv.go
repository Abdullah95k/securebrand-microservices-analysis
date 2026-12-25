// Package testenv gives integration tests access to real infrastructure.
// Tests skip unless the SB_TEST_* variables are set (make test-integration
// starts the containers and sets them).
package testenv

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/pg"
)

// Postgres creates a fresh, empty database for the test and returns a pool;
// tests apply the migrations they need (store.Migrate). Requires
// SB_TEST_PG_DSN (a DSN to an admin database).
func Postgres(t testing.TB) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SB_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("SB_TEST_PG_DSN not set")
	}
	ctx := context.Background()
	admin, err := pg.Open(ctx, dsn, 2)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("sba_test_%d", rand.Int64N(1<<40))
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	testDSN := replaceDB(dsn, name)
	pool, err := pg.Open(ctx, testDSN, 10)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		admin.Close()
	})
	return pool
}

// VersionsFromOne makes the versions raised in the database start from 1
// and grow by one, for a test that names them: they follow the time
// (migrations 00052 and 00059).
func VersionsFromOne(t testing.TB, db *pgxpool.Pool) {
	t.Helper()
	for _, q := range []string{`ALTER TABLE analysis.content_index ALTER COLUMN analysis_version SET DEFAULT 0`,
		`ALTER TABLE analysis.media_analyses ALTER COLUMN version SET DEFAULT 1`,
		`CREATE OR REPLACE FUNCTION analysis.next_version(v integer) RETURNS integer LANGUAGE sql STABLE PARALLEL SAFE RETURN v + 1`} {
		if _, err := db.Exec(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
}

func replaceDB(dsn, name string) string {
	q := ""
	if i := strings.IndexByte(dsn, '?'); i >= 0 {
		dsn, q = dsn[:i], dsn[i:]
	}
	i := strings.LastIndexByte(dsn, '/')
	return dsn[:i+1] + name + q
}

// Redis returns a client on a database of its own (1-15), flushed.
// Requires SB_TEST_REDIS_ADDR. A database is claimed through a key in
// database 0, so tests running at once (go test runs packages in parallel)
// never share one; it is released at cleanup, or after 30 minutes.
func Redis(t testing.TB) *redis.Client {
	t.Helper()
	addr := os.Getenv("SB_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("SB_TEST_REDIS_ADDR not set")
	}
	ctx := context.Background()
	admin := redis.NewClient(&redis.Options{Addr: addr})
	db, claim := 0, ""
	for deadline := time.Now().Add(5 * time.Minute); db == 0; time.Sleep(200 * time.Millisecond) {
		for _, n := range rand.Perm(15) {
			key := fmt.Sprintf("sb-analysis-testenv:db:%d", n+1)
			ok, err := admin.SetNX(ctx, key, os.Getpid(), 30*time.Minute).Result()
			if err != nil {
				t.Fatal(err)
			}
			if ok {
				db, claim = n+1, key
				break
			}
		}
		if db == 0 && time.Now().After(deadline) {
			t.Fatal("testenv: no free Redis database")
		}
	}
	c := redis.NewClient(&redis.Options{Addr: addr, DB: db})
	if err := c.FlushDB(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = c.Close()
		_ = admin.Del(context.Background(), claim).Err()
		_ = admin.Close()
	})
	return c
}

// Kafka returns the broker list. Requires SB_TEST_KAFKA_BROKERS.
func Kafka(t testing.TB) []string {
	t.Helper()
	b := os.Getenv("SB_TEST_KAFKA_BROKERS")
	if b == "" {
		t.Skip("SB_TEST_KAFKA_BROKERS not set")
	}
	return strings.Split(b, ",")
}

// TopicPrefix returns a unique prefix so tests sharing a broker never see
// each other's records.
func TopicPrefix() string { return fmt.Sprintf("t%d.", rand.Int64N(1<<40)) }
