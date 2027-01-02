package archive

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// TestSetComments: page by page the comments under the accounts and posts, each
// once, and no more rows than allowed.
func TestSetComments(t *testing.T) {
	admin, db := testDB(t)
	ctx := context.Background()
	if err := db.CheckSet(ctx); err == nil {
		t.Fatal("a table without the columns is fine")
	}
	admin("ALTER TABLE %[1]s.comments ADD COLUMN partial Bool, ADD COLUMN account_id String, ADD COLUMN published_at Nullable(DateTime64(6, 'UTC'))")
	if err := db.CheckSet(ctx); err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	w := Window{From: day, Until: day.AddDate(0, 0, 5)}
	const n = 200_000
	// Every thousandth comment is the page's, and every thousandth after it the post's.
	insert := `INSERT INTO %[1]s.comments (event_id, platform, kind, id, observed_at, version, text, partial, account_id, post_id, published_at) SELECT toString(number), `
	from := ` if(number % 1000 = 0, 'tt:account:1', 'tt:account:2'), if(number % 1000 = 1, 'tt:post:7', 'tt:post:8'), `
	admin(insert+`'tt', 'comment', concat('tt:comment:', toString(number)), ?, 1, 'نص', false,`+from+`? FROM numbers(?)`, day.Add(time.Hour), day.Add(time.Minute), n)
	admin(insert+`'tt', 'comment', concat('tt:comment:', toString(number)), ?, 2, 'نص', false,`+from+`? FROM numbers(10)`, day.Add(2*time.Hour), day.Add(time.Minute)) // edited
	admin(insert+`'tt', 'comment', concat('tt:comment:n', toString(number)), ?, 1, 'نص', false,`+from+`NULL FROM numbers(1)`, day.Add(time.Hour))                      // published at no known time
	admin(insert+`'tt', 'comment', concat('tt:comment:e', toString(number)), ?, 1, '', false,`+from+`? FROM numbers(1)`, day.Add(time.Hour), day.Add(time.Minute))     // no text
	admin(insert+`'tt', 'comment', concat('tt:comment:p', toString(number)), ?, 1, 'نص', true,`+from+`? FROM numbers(1)`, day.Add(time.Hour), day.Add(time.Minute))    // partial
	admin(insert+`'tt', 'comment', concat('tt:comment:o', toString(number)), ?, 1, 'نص', false,`+from+`? FROM numbers(1)`, day.Add(time.Hour), day.Add(-time.Minute))  // published too early
	admin(insert+`'fb', 'comment', concat('fb:comment:', toString(number)), ?, 1, 'نص', false,`+from+`? FROM numbers(1)`, day.Add(time.Hour), day.Add(time.Minute))    // another platform
	admin(`OPTIMIZE TABLE %[1]s.comments FINAL`)
	want := []string{"tt:comment:n0"}
	for i := 0; i < n; i += 1000 {
		want = append(want, fmt.Sprintf("tt:comment:%d", i), fmt.Sprintf("tt:comment:%d", i+1))
	}
	slices.Sort(want)
	keys := []string{"tt:account:1", "tt:post:7", "fb:account:9"}

	const size = 150
	var got []string
	var read atomic.Uint64
	for after := ""; ; after = got[len(got)-1] {
		ids, err := db.SetComments(ctx, day, w, "tt", after, keys, size, 10*n, &read)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, ids...)
		if len(ids) < size {
			break
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%d comments, want %d", len(got), len(want))
	}
	if read.Load() > 2*n {
		t.Errorf("%d rows read in three pages of a table of %d", read.Load(), n)
	}
	if _, err := db.SetComments(ctx, day, w, "tt", "", keys, size, 1000, nil); !errors.Is(err, ErrTooManyRows) {
		t.Fatalf("over the rows: %v", err)
	}
	if ids, err := db.SetComments(ctx, day.AddDate(0, -1, 0), w, "tt", "", keys, size, n, nil); err != nil || len(ids) != 0 {
		t.Fatalf("the month before: %d comments, %v", len(ids), err)
	}
	c, err := db.CountSet(ctx, w, "tt", keys, nil)
	if err != nil || c.Comments != int64(len(want)) || c.Posts != 2 {
		t.Fatalf("counted %+v, %v", c, err)
	}
}
