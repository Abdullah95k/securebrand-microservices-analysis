package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
)

// TestCommentsStored: the count tells how long after their text the comments
// set aside were read, and how many of the ranking's rows could be among
// their post's best; it names no comment.
func TestCommentsStored(t *testing.T) {
	db := testenv.Postgres(t)
	ctx := context.Background()
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	st := store.New(db, time.UTC)
	if err := st.EnsureMonths(ctx, time.Now(), time.Now().AddDate(0, -1, 0)); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		// 150 comments of one post with 1 to 150 likes, 50 without any.
		`INSERT INTO analysis.comment_ranks (content_id, post_id, platform, score, counted_at)
			SELECT 'tt:comment:' || n, 'tt:post:1', 'tiktok', greatest(n - 50, 0), now() FROM generate_series(1, 200) n`,
		// All set aside two days ago; four read since: after 5 minutes, after
		// 2 hours, after a day and a half, and one 2 minutes after its text
		// had come a second time.
		`INSERT INTO analysis.comment_holds (content_id, created_at, platform, post_id, source_id, observed_at, item, held_at, updated_at, read_at)
			SELECT 'tt:comment:' || n, now(), 'tiktok', 'tt:post:1', 'tt:account:1', now(), '{}', at, CASE n WHEN 200 THEN at + interval '30 hours' ELSE at END,
				CASE n WHEN 197 THEN at + interval '5 minutes' WHEN 198 THEN at + interval '2 hours' WHEN 199 THEN at + interval '36 hours'
					WHEN 200 THEN at + interval '30 hours 2 minutes' END
			FROM generate_series(1, 200) n, (SELECT now() - interval '2 days' AS at) x`,
		`INSERT INTO analysis.comment_holds (content_id, created_at, platform, post_id, source_id, observed_at, item)
			VALUES ('fb:comment:1', now(), 'facebook', 'fb:post:1', 'fb:page:1', now(), '{}')`,
		// A table with partitions counts as one.
		`INSERT INTO analysis.content_items (created_at, content_id, platform, kind, source_id, text, first_seen_at, last_seen_at)
			SELECT now() - (n % 2) * interval '1 month', 'tt:comment:' || n, 'tiktok', 'comment', 'tt:account:1', repeat('x', 200), now(), now() FROM generate_series(1, 3000) n`,
		`ANALYZE analysis.comment_ranks`, `ANALYZE analysis.content_items`,
	} {
		if _, err := db.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	var b bytes.Buffer
	if err := commentsStored(ctx, st, 100, &b); err != nil {
		t.Fatal(err)
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	for _, want := range []string{
		"over 10m after their text, in 100 over 1h after their text, in 100 over 6h after their text, in 100 over 24h after their text, in 100 " +
			"tiktok 200 75.0 0.5 4 50.0 50.0 25.0 25.0 facebook 1 0.0 0.0 0 - - - -",
		"the ranking, 100 in 100 of the table's pages: 200 rows, 75.0 in 100 with a like",
		"best 50: 25.0 in 100", "best 100: 50.0 in 100", "best 200: 75.0 in 100",
		"comment_ranks 200 0.00", "bytes a row content_items 3000 0.00", "nothing changed",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	for _, id := range []string{"tt:", "fb:"} {
		if strings.Contains(out, id) {
			t.Errorf("an ID (%s) in:\n%s", id, b.String())
		}
	}
	for _, sample := range []float64{0, -1, 101} {
		if err := commentsStored(ctx, st, sample, &b); err == nil {
			t.Errorf("--sample %g is taken", sample)
		}
	}
}
