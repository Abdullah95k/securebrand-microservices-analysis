package archive

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// TestSampledComments: page by page exactly the comments core.InSample takes
// in, each once, and a page reads a small part of the table.
func TestSampledComments(t *testing.T) {
	admin, db := testDB(t)
	ctx := context.Background()
	admin("ALTER TABLE %[1]s.comments ADD COLUMN partial Bool")
	day := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	w := Window{From: day, Until: day.AddDate(0, 0, 5)}
	const n = 200_000
	insert := `INSERT INTO %[1]s.comments (event_id, platform, kind, id, observed_at, version, text, partial) SELECT toString(number), `
	admin(insert+`'tt', 'comment', concat('tt:comment:', toString(number)), ?, 1, 'نص', false FROM numbers(?)`, day.Add(time.Hour), n)
	admin(insert+`'tt', 'comment', concat('tt:comment:', toString(number)), ?, 2, 'نص', false FROM numbers(100)`, day.Add(2*time.Hour)) // edited
	admin(insert+`'tt', 'comment', concat('tt:comment:e', toString(number)), ?, 1, '', false FROM numbers(100)`, day.Add(time.Hour))    // no text
	admin(insert+`'tt', 'comment', concat('tt:comment:p', toString(number)), ?, 1, 'نص', true FROM numbers(100)`, day.Add(time.Hour))   // partial
	admin(insert+`'tt', 'comment', concat('tt:comment:o', toString(number)), ?, 1, 'نص', false FROM numbers(100)`, day.Add(-time.Hour)) // too old
	admin(insert+`'fb', 'comment', concat('fb:comment:', toString(number)), ?, 1, 'نص', false FROM numbers(100)`, day.Add(time.Hour))   // another platform
	admin(`OPTIMIZE TABLE %[1]s.comments FINAL`)

	for _, share := range []float64{0.013, 1} {
		var want []string
		for i := range n {
			if id := fmt.Sprintf("tt:comment:%d", i); core.InSample(id, share) {
				want = append(want, id)
			}
		}
		slices.Sort(want)
		size := len(want)/3 + 1
		var got []string
		var read atomic.Uint64
		for after := ""; ; after = got[len(got)-1] {
			ids, err := db.SampledComments(ctx, day, w, "tt", after, share, size, &read)
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, ids...)
			if len(ids) < size {
				break
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("share %v: %d comments, want %d", share, len(got), len(want))
		}
		if read.Load() > 2*n {
			t.Errorf("share %v: %d rows read in three pages of a table of %d", share, read.Load(), n)
		}
	}
	var read atomic.Uint64
	if ids, err := db.SampledComments(ctx, day, w, "tt", "", 0.5, 100, &read); err != nil || len(ids) != 100 || read.Load() > 40_000 {
		t.Fatalf("a small page: %d comments, %d rows read, %v", len(ids), read.Load(), err)
	}
	if ids, err := db.SampledComments(ctx, day.AddDate(0, -1, 0), w, "tt", "", 1, 100, &read); err != nil || len(ids) != 0 {
		t.Fatalf("the month before: %d comments, %v", len(ids), err)
	}
}
