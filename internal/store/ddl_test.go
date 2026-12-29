package store

import (
	"context"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	analysismigrations "github.com/abdullah95k/securebrand-microservices-analysis/migrations"
)

// nightlyCopy reads every table, as pg_dump does, until the returned done is
// called: nothing that wants a table for itself gets it meanwhile.
func nightlyCopy(t *testing.T, s *Store) (done func()) {
	t.Helper()
	ctx := context.Background()
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, `SELECT format('%I.%I', schemaname, tablename) FROM pg_tables WHERE schemaname = 'analysis'`)
	if err != nil {
		t.Fatal(err)
	}
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "LOCK TABLE "+strings.Join(tables, ", ")+" IN ACCESS SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	return func() { _ = tx.Rollback(ctx) }
}

// A start during the nightly copy waits for nothing when everything is
// there, a new month included (29 Dec 2026: 17 minutes of standstill).
func TestStartDuringTheNightlyCopy(t *testing.T) {
	s := testStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := s.EnsureFaces(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureEmbeddings(ctx, 8, "test"); err != nil {
		t.Fatal(err)
	}
	defer nightlyCopy(t, s)()
	defer func(was time.Duration) { ddlPatience = was }(ddlPatience)
	ddlPatience = 0 // the first wait for a table would fail it
	start := time.Now()
	if err := s.EnsureFaces(ctx); err != nil {
		t.Errorf("faces: %v", err)
	}
	if err := s.EnsureEmbeddings(ctx, 8, "test"); err != nil {
		t.Errorf("embeddings: %v", err)
	}
	if err := s.EnsureWindow(ctx, time.Now().AddDate(1, 0, 0), 1, 2); err != nil {
		t.Errorf("months: %v", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("took %s", took)
	}
}

// What is missing waits for its table without holding up those who read it,
// and is made once the table is free.
func TestAMissingColumnHoldsNobodyUp(t *testing.T) {
	s := testStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := s.EnsureFaces(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `ALTER TABLE analysis.faces DROP COLUMN frame`); err != nil {
		t.Fatal(err)
	}
	defer func(was time.Duration) { ddlPause = was }(ddlPause)
	ddlPause = 500 * time.Millisecond
	copied := nightlyCopy(t, s)
	made := make(chan error, 1)
	go func() { made <- s.EnsureFaces(ctx) }()
	time.Sleep(200 * time.Millisecond) // it waits by now, and the next reader behind it
	start := time.Now()
	if n := count(t, s, `SELECT count(*) FROM analysis.faces`); n != 0 {
		t.Fatal(n)
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("a reader waited %s", took)
	}
	select {
	case err := <-made:
		t.Fatalf("done while the table was in use: %v", err)
	default:
	}
	copied()
	if err := <-made; err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(frame) FROM analysis.faces`); n != 0 {
		t.Fatal(n)
	}
}

// Another version's functions and triggers are put right, and only those.
func TestFacesPutsRightWhatDiffers(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	missing := func() int {
		t.Helper()
		m, err := facesMissing(ctx, s.DB)
		if err != nil {
			t.Fatal(err)
		}
		return len(m)
	}
	if err := s.EnsureFaces(ctx); err != nil {
		t.Fatal(err)
	}
	if n := missing(); n != 0 {
		t.Fatalf("%d parts missing right after making them", n)
	}
	for _, q := range []string{
		`CREATE OR REPLACE FUNCTION analysis.face_publish_faces() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$`,
		`CREATE OR REPLACE TRIGGER face_publish_update AFTER UPDATE ON analysis.persons REFERENCING NEW TABLE AS new_rows
			FOR EACH STATEMENT EXECUTE FUNCTION analysis.face_publish_persons()`,
		`DROP TRIGGER face_publish_delete ON analysis.face_groups`,
		`DROP INDEX analysis.faces_person`,
	} {
		if _, err := s.DB.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if n := missing(); n != 4 {
		t.Fatalf("%d parts differ, want 4", n)
	}
	if err := s.EnsureFaces(ctx); err != nil {
		t.Fatal(err)
	}
	if n := missing(); n != 0 {
		t.Fatalf("%d parts still differ", n)
	}
}

// Every migration that runs in a transaction ends its waits for a table;
// nothing else of a file changes.
func TestMigrationsEndTheirWaits(t *testing.T) {
	files, err := fs.Glob(analysismigrations.FS, "*.sql")
	if err != nil || len(files) < 79 {
		t.Fatal(len(files), err)
	}
	for _, f := range files {
		was, err := fs.ReadFile(analysismigrations.FS, f)
		if err != nil {
			t.Fatal(err)
		}
		got, err := fs.ReadFile(patientMigrations{analysismigrations.FS}, f)
		if err != nil {
			t.Fatal(err)
		}
		want := !strings.Contains(string(was), "NO TRANSACTION")
		if n := strings.Count(string(got), ddlLockTimeout); (n == 1) != want || n > 1 {
			t.Errorf("%s: the limit is there %d times", f, n)
		}
		if strings.Replace(string(got), ddlLockTimeout+";\n", "", 1) != string(was) {
			t.Errorf("%s: something else changed", f)
		}
	}
}
