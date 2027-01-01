package store

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/location"
)

// atOnce runs f in n workers, each the given times over, and fails the test on
// the first error: a deadlock ends one of its two transactions with one.
func atOnce(t *testing.T, n, times int, f func(worker, round int) error) {
	t.Helper()
	var wg sync.WaitGroup
	for w := range n {
		wg.Go(func() {
			for r := range times {
				if err := f(w, r); err != nil {
					t.Errorf("worker %d, round %d: %v", w, r, err)
					return
				}
			}
		})
	}
	wg.Wait()
}

// TestIngestWritesTheDaysInOrder: batches of several platforms stored at once
// add to the same few rows of the day, and never wait for each other in a
// circle (analysis.ingest.comment_workers).
func TestIngestWritesTheDaysInOrder(t *testing.T) {
	s := testStore(t)
	s.CommentShare = 0.1
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	platforms := []string{"facebook", "instagram", "tiktok", "youtube"}
	const workers, rounds = 4, 60
	atOnce(t, workers, rounds, func(w, r int) error {
		var items []*core.Item
		for i, p := range platforms {
			it := comment(fmt.Sprintf("fb:comment:%d-%d-%d", w, r, i), "تعليق", at, fmt.Sprintf("a%d-%d", w, i))
			it.Platform = p
			items = append(items, it)
		}
		_, err := s.Ingest(context.Background(), items, plan)
		return err
	})
	var n int
	if err := s.DB.QueryRow(context.Background(), `SELECT min(received) FROM analysis.comment_sample_daily`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != workers*rounds {
		t.Errorf("%d comments counted on a platform, want %d", n, workers*rounds)
	}
}

// TestIngestWritesNamesInOrder: batches with comments by the same people,
// whose names state a place in one and nothing in another.
func TestIngestWritesNamesInOrder(t *testing.T) {
	s := testStore(t)
	s.CommentShare = 1e-9
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	const people = 20
	atOnce(t, 4, 60, func(w, r int) error {
		var items []*core.Item
		for p := range people {
			var states []location.Observation
			if rand.IntN(2) == 0 { // #nosec G404 -- a test's mix
				states = iqName
			}
			author := fmt.Sprintf("tt:account:%d", p)
			items = append(items, &core.Item{ContentID: fmt.Sprintf("tt:comment:%d-%d-%d", w, r, p), Platform: "tiktok", Kind: core.KindComment,
				SourceID: "tt:account:900", ThreadID: fmt.Sprintf("tt:post:%d", w), AuthorID: author, AuthorKey: []byte(author), CreatedAt: at,
				ObservedAt: at, Text: "حلو", Status: core.StatusVisible, Version: 1, AuthorNameRead: true, AuthorLocation: states})
		}
		_, err := s.Ingest(context.Background(), items, plan)
		return err
	})
}

// TestWakingFilesWaitsForNobody: a file somebody else holds is left as it is,
// and the others are woken, so two who wake the same files can't wait for each
// other.
func TestWakingFilesWaitsForNobody(t *testing.T) {
	s := testStore(t)
	s.PagesFirst = true
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, id := range []string{"picture", "banner", "one", "two"} {
		j := &core.MediaJob{MediaID: id, OwnerContentID: "tt:account:1", SourceID: "tt:account:1", Platform: "tiktok", Kind: "image",
			Role: map[string]string{"picture": "profile_picture", "banner": "banner"}[id], Bucket: "b", Key: id,
			AckFormat: core.AckContract, DeleteAfter: time.Now().Add(72 * time.Hour)}
		if j.Role == "" {
			j.OwnerContentID, j.Role = "tt:comment:1", "attachment"
		}
		if _, err := s.InsertMediaJobs(ctx, []*core.MediaJob{j}, "analysis"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.media_jobs SET not_before = now() + interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM analysis.media_jobs WHERE media_id IN ('picture', 'one') FOR UPDATE`); err != nil {
			return err
		}
		if n, err := s.WakePageMedia(ctx, []string{"tt:account:1"}); err != nil || n != 1 {
			return fmt.Errorf("%d pages' pictures marked, want the banner: %w", n, err)
		}
		if n, err := s.WakeMediaOf(ctx, []string{"tt:comment:1"}); err != nil || n != 1 {
			return fmt.Errorf("%d files woken, want the one nobody holds: %w", n, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// The next item of the account wakes the one left out.
	if n, err := s.WakePageMedia(ctx, []string{"tt:account:1"}); err != nil || n != 1 {
		t.Fatalf("%d marked afterwards, want the picture: %v", n, err)
	}
}
