package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"path"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// A change of a table waits until everybody who is reading it has finished,
// and everybody who comes after it waits behind it. On 29 Dec 2026 a restart
// during the nightly copy (which reads every table) waited 17 minutes like
// that, and with it all reading of pictures. So a change that runs while
// others work gives up its place after 3 seconds and tries again later.

// ddlLockTimeout ends a wait for a lock (SQLSTATE 55P03). SET LOCAL lasts
// for the transaction only, as PgBouncer's transaction pooling requires.
const ddlLockTimeout = "SET LOCAL lock_timeout = '3s'"

// ddlPatience is how long a change is tried in all, longer than the nightly
// copy takes (36 minutes), and ddlPause the wait between two tries.
var (
	ddlPatience = 45 * time.Minute
	ddlPause    = 10 * time.Second
)

// lockTimedOut reports whether err is a wait for a lock that was ended.
func lockTimedOut(err error) bool {
	var e *pgconn.PgError
	return errors.As(err, &e) && e.Code == "55P03"
}

// patiently runs fn, and again after a pause while a table it needs is in
// use. fn must leave nothing half done and end its waits by itself
// (ddlLockTimeout).
func patiently(ctx context.Context, what string, fn func() error) error {
	start := time.Now()
	for {
		err := fn()
		if !lockTimedOut(err) {
			return err
		}
		if time.Since(start)+ddlPause > ddlPatience {
			return fmt.Errorf("%s: a table stayed in use for %s: %w", what, time.Since(start).Round(time.Second), err)
		}
		slog.Warn("analysis store: a table is in use; the change waits and holds nobody up", "change", what,
			"for", time.Since(start).Round(time.Second).String())
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(ddlPause):
		}
	}
}

// change runs fn, which changes tables, in one transaction, patiently.
func (s *Store) change(ctx context.Context, what string, fn func(pgx.Tx) error) error {
	return patiently(ctx, what, func() error {
		return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, ddlLockTimeout); err != nil {
				return err
			}
			return fn(tx)
		})
	})
}

// patientMigrations are the migrations, each of those that run in a
// transaction starting with ddlLockTimeout. One that needs longer waits sets
// its own.
type patientMigrations struct{ fs.FS }

const gooseUp = "-- +goose Up\n"

func (m patientMigrations) Open(name string) (fs.File, error) {
	f, err := m.FS.Open(name)
	if err != nil || path.Ext(name) != ".sql" {
		return f, err
	}
	defer func() { _ = f.Close() }()
	text, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	sql := string(text)
	if !strings.Contains(sql, "-- +goose NO TRANSACTION") {
		sql = strings.Replace(sql, gooseUp, gooseUp+ddlLockTimeout+";\n", 1)
	}
	return &migrationFile{Reader: bytes.NewReader([]byte(sql)), info: info}, nil
}

type migrationFile struct {
	*bytes.Reader
	info fs.FileInfo
}

func (f *migrationFile) Stat() (fs.FileInfo, error) { return f.info, nil }
func (f *migrationFile) Close() error               { return nil }
