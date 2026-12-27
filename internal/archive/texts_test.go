package archive

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// textSchema is what the platform adds to its tables for the vectors, and its
// tables of them.
var textSchema = []string{
	`ALTER TABLE %[1]s.comments ADD COLUMN written_at DateTime64(3, 'UTC') DEFAULT now64(3),
		ADD COLUMN text_hash FixedString(16) MATERIALIZED sipHash128(text), ADD INDEX idx_written_at written_at TYPE minmax GRANULARITY 1`,
	`ALTER TABLE %[1]s.posts ADD COLUMN written_at DateTime64(3, 'UTC') DEFAULT now64(3),
		ADD COLUMN full_text String ALIAS arrayStringConcat(arrayFilter(x -> match(x, '\\S'), [title, text, description]), '\n\n')`,
	`ALTER TABLE %[1]s.posts ADD COLUMN text_hash FixedString(16) MATERIALIZED sipHash128(full_text)`,
	`CREATE TABLE %[1]s.text_vectors_512 (text_hash FixedString(16), piece UInt16, pieces UInt16, model LowCardinality(String),
		vector Array(Int8), made_at DateTime64(3, 'UTC')) ENGINE = ReplacingMergeTree(made_at) PARTITION BY model ORDER BY (text_hash, piece)
		SETTINGS index_granularity = 256`,
}

func texts(ts []HashedText) (out []string) {
	for _, t := range ts {
		out = append(out, t.Text)
	}
	slices.Sort(out)
	return out
}

func TestTexts(t *testing.T) {
	admin, db := testDB(t)
	ctx := context.Background()
	if err := db.CheckTexts(ctx, CommentTexts, 512); err == nil || !strings.Contains(err.Error(), "written_at") {
		t.Fatalf("without the columns: %v", err)
	}
	if at, err := db.FirstText(ctx, CommentTexts); err != nil || !at.IsZero() {
		t.Fatalf("an empty table begins at %v, %v", at, err)
	}
	for _, s := range textSchema {
		admin(s)
	}
	for c, dims := range map[TextColumn]int{CommentTexts: 512, PostTexts: 512} {
		if err := db.CheckTexts(ctx, c, dims); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	add := func(id, text string, version int, observed, written time.Time) {
		admin("INSERT INTO %[1]s.comments (event_id, platform, id, observed_at, version, text, written_at) VALUES (?, 'tt', ?, ?, ?, ?, ?)",
			fmt.Sprint(id, version), id, observed, version, text, written)
	}
	november := now.AddDate(0, -1, 0)
	add("tt:comment:1", "one", 1, now, now)
	add("tt:comment:1", "one", 2, now, now) // counted again
	add("tt:comment:1", "one, edited", 3, now, now.Add(time.Minute))
	add("tt:comment:2", "two", 1, now, now)
	add("tt:comment:3", "one", 1, now, now) // another's same words
	add("tt:comment:4", "", 1, now, now)
	add("tt:comment:6", "late", 1, november, now)
	add("tt:comment:7", "older", 1, november, november)

	// By the time they were written.
	w := Window{From: now.Add(-time.Hour), Until: now.Add(time.Minute)}
	var read atomic.Uint64
	got, err := db.TextsWritten(ctx, CommentTexts, w, "", 10, 1e6, &read)
	if err != nil || !slices.Equal(texts(got), []string{"late", "one", "two"}) || read.Load() == 0 {
		t.Fatalf("written in the hour: %q, %v, %d rows", texts(got), err, read.Load())
	}
	first, err := db.TextsWritten(ctx, CommentTexts, w, "", 2, 1e6, &read)
	if err != nil || len(first) != 2 || len(first[0].Hash) != 16 {
		t.Fatalf("the first two: %q, %v", first, err)
	}
	rest, err := db.TextsWritten(ctx, CommentTexts, w, first[1].Hash, 2, 1e6, &read)
	if err != nil || !slices.Equal(texts(append(first, rest...)), []string{"late", "one", "two"}) {
		t.Fatalf("and the rest: %q, %v", rest, err)
	}
	if _, err := db.TextsWritten(ctx, CommentTexts, w, "", 2, 1, &read); !errors.Is(err, ErrTooManyRows) {
		t.Fatalf("over the rows allowed: %v", err)
	}

	// In the order of the table.
	if at, err := db.FirstText(ctx, CommentTexts); err != nil || !at.Equal(november) {
		t.Fatalf("the oldest record is of %v, %v", at, err)
	}
	var all []HashedText
	var calls int
	for after, more := "", true; more; calls++ {
		var page []HashedText
		if page, after, more, err = db.TextsAfter(ctx, CommentTexts, now, "tt", after, 3, 1e6, &read); err != nil {
			t.Fatal(err)
		}
		all = append(all, page...)
	}
	if !slices.Equal(texts(all), []string{"one", "one", "one, edited", "two"}) || calls != 2 {
		t.Fatalf("December's: %q in %d calls", texts(all), calls)
	}
	// More texts of one item than a call takes: it goes on all the same.
	if page, last, more, err := db.TextsAfter(ctx, CommentTexts, now, "tt", "", 2, 1e6, &read); err != nil || len(page) != 2 || last != "tt:comment:1" || !more {
		t.Fatalf("one item's texts: %q, %q, %v, %v", texts(page), last, more, err)
	}
	if page, _, more, err := db.TextsAfter(ctx, CommentTexts, november, "tt", "", 10, 1e6, &read); err != nil || more || !slices.Equal(texts(page), []string{"late", "older"}) {
		t.Fatalf("November's: %q, %v, %v", texts(page), more, err)
	}

	// Which have a vector: all pieces, of this model.
	hash := map[string]string{}
	for _, h := range append(all, got...) {
		hash[h.Text] = h.Hash
	}
	vec := func(text string, piece, pieces int, model string) {
		admin("INSERT INTO %[1]s.text_vectors_512 (text_hash, piece, pieces, model, vector, made_at) VALUES (sipHash128(?), ?, ?, ?, [1, 2], now64(3))", text, piece, pieces, model)
	}
	vec("one", 1, 1, "m")
	vec("two", 1, 2, "m") // its second piece is missing
	vec("late", 1, 1, "another")
	ask := []string{hash["one"], hash["two"], hash["late"]}
	if have, err := db.WithVector(ctx, 512, "m", ask, 1e6, &read); err != nil || len(have) != 1 || !have[hash["one"]] {
		t.Fatalf("with a vector: %v, %v", have, err)
	}
	vec("two", 2, 2, "m")
	if have, err := db.WithVector(ctx, 512, "m", ask, 1e6, &read); err != nil || len(have) != 2 || !have[hash["two"]] {
		t.Fatalf("with both pieces: %v, %v", have, err)
	}

	// A post's title, text and description are one text.
	admin("INSERT INTO %[1]s.posts (event_id, platform, id, observed_at, version, title, text, description, written_at) VALUES ('a', 'yt', 'yt:post:1', ?, 1, 'Title', ' ', 'About', ?)", now, now)
	if page, _, _, err := db.TextsAfter(ctx, PostTexts, now, "yt", "", 10, 1e6, &read); err != nil || !slices.Equal(texts(page), []string{"Title\n\nAbout"}) {
		t.Fatalf("a post's: %q, %v", texts(page), err)
	}
	if page, err := db.TextsWritten(ctx, PostTexts, w, "", 10, 1e6, &read); err != nil || !slices.Equal(texts(page), []string{"Title\n\nAbout"}) {
		t.Fatalf("a post's, by when it was written: %q, %v", texts(page), err)
	}
}
