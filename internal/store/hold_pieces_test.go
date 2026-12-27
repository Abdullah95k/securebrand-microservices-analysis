package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// bothHolds runs a test on the held comments as one table and in pieces.
func bothHolds(t *testing.T, test func(t *testing.T, s *Store)) {
	t.Helper()
	t.Run("one table", func(t *testing.T) { test(t, testStore(t)) })
	t.Run("in pieces", func(t *testing.T) {
		s := testStore(t)
		if n, err := s.HoldPieces(context.Background(), time.Now()); err != nil || n != 1 {
			t.Fatalf("%d pieces made: %v", n, err)
		}
		test(t, s)
	})
}

// TestHoldPieces: the table goes in pieces once, with the comments held before
// in its first; then each comment goes to the piece of its time, one with news
// moves there from an earlier one, and pieces are made ahead, or by the first
// comment that finds none.
func TestHoldPieces(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Truncate(holdPiece).Add(time.Hour) // an hour into a piece
	held := func(id, text string, minute int) *core.Item {
		it := counted(comment(id, text, at, "u1"), 0)
		it.ObservedAt = at.Add(time.Duration(minute) * time.Minute)
		it.Version = it.ObservedAt.UnixMicro()
		return it
	}
	in := func(id string) (table, text string) {
		t.Helper()
		if n := count(t, s, `SELECT count(*) FROM analysis.comment_holds WHERE content_id = $1`, id); n != 1 {
			t.Fatalf("%s is there %d times", id, n)
		}
		if err := s.DB.QueryRow(ctx, `SELECT c.relname, h.item->>'Text' FROM analysis.comment_holds h JOIN pg_class c ON c.oid = h.tableoid
			WHERE h.content_id = $1`, id).
			Scan(&table, &text); err != nil {
			t.Fatal(err)
		}
		return table, text
	}
	want := func(id, table, text string) {
		t.Helper()
		if gotTable, gotText := in(id); gotTable != table || gotText != text {
			t.Fatalf("%s: %q in %s, want %q in %s", id, gotText, gotTable, text, table)
		}
	}
	for _, id := range []string{"fb:comment:1", "fb:comment:2", "fb:comment:3"} {
		holdAt(t, s, held(id, "قديم", 0), false, true, at)
	}
	want("fb:comment:1", "comment_holds", "قديم")

	for i, made := range []int{1, 1, 0} { // its own, then the next, then none
		if n, err := s.HoldPieces(ctx, at); err != nil || n != made {
			t.Fatalf("run %d: %d pieces made, want %d: %v", i+1, n, made, err)
		}
	}
	first, now, next := holdsFirst, holdPieceName(at), holdPieceName(at.Add(holdPiece))
	want("fb:comment:1", first, "قديم")

	// The same again stays where it is; news moves; a new one goes to now's.
	holdAt(t, s, held("fb:comment:1", "قديم", 1), false, true, at)
	want("fb:comment:1", first, "قديم")
	holdAt(t, s, held("fb:comment:2", "جديد", 1), false, true, at)
	want("fb:comment:2", now, "جديد")
	holdAt(t, s, held("fb:comment:4", "أول مرة", 1), false, true, at)
	want("fb:comment:4", now, "أول مرة")
	// An older record doesn't move it, in the same piece or from the next.
	holdAt(t, s, held("fb:comment:2", "قبل", 0), false, true, at)
	holdAt(t, s, held("fb:comment:2", "قبل", 0), false, true, at.Add(holdPiece))
	want("fb:comment:2", now, "جديد")
	holdAt(t, s, held("fb:comment:2", "أجدد", 2), true, true, at.Add(holdPiece))
	want("fb:comment:2", next, "أجدد")
	if n := count(t, s, `SELECT count(*) FROM analysis.comment_holds WHERE left_out AND content_id = 'fb:comment:2' AND held_at < updated_at`); n != 1 {
		t.Fatal("moved: not left out, or its first time is lost")
	}

	// What became of a comment is written wherever it is.
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.comment_holds SET status = 'deleted' WHERE content_id = 'fb:comment:3'`); err != nil {
		t.Fatal(err)
	}
	holdAt(t, s, held("fb:comment:3", "رجع", 1), false, true, at)
	want("fb:comment:3", now, "رجع")
	if n := count(t, s, `SELECT count(*) FROM analysis.comment_holds WHERE status = 'visible'`); n != 4 {
		t.Fatalf("%d visible, want 4", n)
	}

	// No piece made for the time: the comment's batch makes it.
	late := at.Add(10 * 24 * time.Hour)
	holdAt(t, s, held("fb:comment:5", "بعد", 1), false, true, late)
	want("fb:comment:5", holdPieceName(late), "بعد")

	// A piece goes with everything in it, and the rest stays.
	if _, err := s.DB.Exec(ctx, `DROP TABLE analysis.`+next); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.comment_holds`); n != 4 {
		t.Fatalf("%d comments left, want 4", n)
	}
	// The sample for the report finds its comments in every piece.
	if _, err := s.DB.Exec(ctx, `ANALYZE analysis.comment_holds`); err != nil {
		t.Fatal(err)
	}
	if some, err := s.SomeHeld(ctx, 10, nil, 0); err != nil || len(some) != 4 {
		t.Fatalf("%d in the sample, want 4: %v", len(some), err)
	}

	// The migration's way back makes one table of them again.
	migrateTo(t, s, 73)
	if n := count(t, s, `SELECT count(*) FROM analysis.comment_holds h JOIN pg_class c ON c.oid = h.tableoid WHERE c.relname = 'comment_holds'`); n != 4 {
		t.Fatalf("%d comments in one table again, want 4", n)
	}
}

// TestHoldPiecesWhileWriting: comments keep being held, and none is lost or
// held twice, while the table is put in pieces.
func TestHoldPiecesWhileWriting(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	s.CommentShare, s.CommentTop, s.ShortHolds = 0.000001, 1, true
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	const writers, batches, size = 3, 40, 10
	started := make(chan struct{}, writers)
	errs := make([]error, writers+1)
	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for b := range batches {
				var items []*core.Item
				for i := range size {
					// Each comment comes twice, the second time with news.
					it := counted(comment(fmt.Sprintf("fb:comment:%d-%d-%d", w, b/2, i), fmt.Sprintf("نص %d", b%2), at, "u1"), 0)
					it.ObservedAt = at.Add(time.Duration(b) * time.Second)
					it.Version = it.ObservedAt.UnixMicro()
					items = append(items, it)
				}
				if _, err := s.Ingest(ctx, items, plan); err != nil {
					errs[w] = errors.Join(errs[w], err)
				}
				if b == 5 {
					started <- struct{}{}
				}
			}
		}()
	}
	for range writers {
		<-started
	}
	for range 2 {
		if _, err := s.HoldPieces(ctx, time.Now()); err != nil {
			errs[writers] = err
		}
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM pg_class WHERE oid = 'analysis.comment_holds'::regclass AND relkind = 'p'`); n != 1 {
		t.Fatal("the table isn't in pieces")
	}
	want := writers * batches / 2 * size
	if n := count(t, s, `SELECT count(*) FROM analysis.comment_holds WHERE item->>'Text' = 'نص 1'`); n != want {
		t.Fatalf("%d comments with their last text, want %d", n, want)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.comment_holds`); n != want {
		t.Fatalf("%d rows, want %d", n, want)
	}
}
