package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// TestDropPiece: a piece waits for nobody longer than 3 seconds, isn't dropped
// with more comments than were looked up, and one a stopped run had taken out
// of the table is finished by the next.
func TestDropPiece(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Truncate(holdPiece)
	if _, err := s.HoldPieces(ctx, at); err != nil {
		t.Fatal(err)
	}
	hold := func(id string, when time.Time) {
		t.Helper()
		it := counted(comment(id, "نص", when, "u1"), 0)
		it.Version = when.UnixMicro()
		holdAt(t, s, it, false, true, when)
	}
	held := func(want int) {
		t.Helper()
		if n := count(t, s, `SELECT count(*) FROM analysis.comment_holds`); n != want {
			t.Fatalf("%d held, want %d", n, want)
		}
	}
	hold("fb:comment:1", at)
	hold("fb:comment:2", at)
	if _, _, err := s.DropPiece(ctx, at, at); err == nil {
		t.Fatal("a piece never looked up was dropped")
	}
	held(2)
	if _, err := s.MoveHeld(ctx, at, []string{"fb:comment:1"}, at.Add(time.Hour)); err == nil {
		t.Fatal("moved within its own piece")
	}

	// Somebody reads the table.
	if err := s.PieceChecked(ctx, at, PieceCheck{Comments: 1, Same: 1}); err != nil {
		t.Fatal(err)
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT count(*) FROM analysis.comment_holds`); err != nil {
		t.Fatal(err)
	}
	if n, busy, err := s.DropPiece(ctx, at, at); err != nil || !busy || n != 0 {
		t.Fatalf("in use: %d dropped, busy %v, %v", n, busy, err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	held(2)

	// One more than was looked up: it goes back.
	if _, _, err := s.DropPiece(ctx, at, at); !errors.Is(err, ErrPieceChanged) {
		t.Fatalf("more than looked up: %v", err)
	}
	held(2)
	hold("fb:comment:3", at)
	held(3)

	// A run stopped between its two steps: the next finishes it.
	if err := s.PieceChecked(ctx, at, PieceCheck{Comments: 3, Same: 3}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `ALTER TABLE analysis.comment_holds DETACH PARTITION analysis.`+holdPieceName(at)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.comment_hold_pieces SET detached_at = now()`); err != nil {
		t.Fatal(err)
	}
	if n, err := s.FinishDrops(ctx); err != nil || n != 1 {
		t.Fatalf("%d finished: %v", n, err)
	}
	if n, err := s.FinishDrops(ctx); err != nil || n != 0 {
		t.Fatalf("%d finished again: %v", n, err)
	}
	held(0)
	if n := count(t, s, `SELECT count(*) FROM pg_class WHERE relname = $1`, holdPieceName(at)); n != 0 {
		t.Fatal("the piece's table is still there")
	}
}

// TestDropPieceLate: a comment put on a list while the drop waits for the table
// stays too, and one found before isn't looked for again.
func TestDropPieceLate(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Truncate(holdPiece)
	now := at.Add(holdPiece)
	for _, p := range []time.Time{at, now} {
		if _, err := s.HoldPieces(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"fb:comment:1", "fb:comment:2", "fb:comment:3"} {
		it := counted(comment(id, "نص", at, "u1"), 0)
		it.Version = at.UnixMicro()
		holdAt(t, s, it, false, true, at)
	}
	if err := s.PieceChecked(ctx, at, PieceCheck{Comments: 3, Same: 3}); err != nil {
		t.Fatal(err)
	}
	const wait = `INSERT INTO analysis.full_read_waiting (content_id, source_id, post_id, created_at) VALUES ($1, 'fb:page:1', 'fb:post:1', now())`
	if _, err := s.DB.Exec(ctx, wait, "fb:comment:1"); err != nil {
		t.Fatal(err)
	}
	// Somebody reads the table until the second comment is on the list.
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT count(*) FROM analysis.comment_holds`); err != nil {
		t.Fatal(err)
	}
	type result struct {
		n    int64
		busy bool
		err  error
	}
	done := make(chan result, 1)
	go func() {
		n, busy, err := s.DropPiece(ctx, at, now)
		done <- result{n, busy, err}
	}()
	const moved = `SELECT moved FROM analysis.comment_hold_pieces WHERE piece = $1`
	for end := time.Now().Add(2 * time.Second); count(t, s, moved, at) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the first one didn't move")
		}
	}
	if _, err := tx.Exec(ctx, wait, "fb:comment:2"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if r := <-done; r.err != nil || r.busy || r.n != 1 {
		t.Fatalf("dropped: %+v", r)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.comment_holds WHERE content_id IN ('fb:comment:1', 'fb:comment:2') AND piece = $1`, now); n != 2 {
		t.Fatalf("%d of the two that wait stayed", n)
	}
	if n := count(t, s, moved, at); n != 2 {
		t.Fatalf("%d counted as moved, want 2", n)
	}
}

// TestDropFirstPiece: the list from before the pieces is found until it has
// gone, goes back to its own place when it holds more than was looked up, and a
// stopped run is finished by the next.
func TestDropFirstPiece(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Truncate(holdPiece)
	first := func(there, ready bool) {
		t.Helper()
		if p, r, err := s.FirstPiece(ctx); err != nil || (p != nil) != there || r != ready {
			t.Fatalf("the first piece: %+v, ready %v, %v", p, r, err)
		}
	}
	first(false, false)
	for _, id := range []string{"fb:comment:1", "fb:comment:2"} {
		it := counted(comment(id, "نص", at, "u1"), 0)
		it.Version = at.UnixMicro()
		holdAt(t, s, it, false, false, at)
	}
	if _, err := s.HoldPieces(ctx, at); err != nil {
		t.Fatal(err)
	}
	first(true, false)
	if err := s.PieceChecked(ctx, HoldsFirst, PieceCheck{Comments: 1, Same: 1}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.DropPiece(ctx, HoldsFirst, time.Now()); !errors.Is(err, ErrPieceChanged) {
		t.Fatalf("more than looked up: %v", err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.comment_holds`); n != 2 {
		t.Fatalf("%d held after it went back, want 2", n)
	}
	first(true, false)
	if ended, err := s.EndedPieces(ctx, at.AddDate(1, 0, 0), false); err != nil || len(ended) != 1 || !ended[0].Start.Equal(at) {
		t.Fatalf("the pieces that ended: %+v, %v", ended, err)
	}

	if err := s.PieceChecked(ctx, HoldsFirst, PieceCheck{Comments: 2, Same: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `ALTER TABLE analysis.comment_holds DETACH PARTITION analysis.comment_holds_first`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.comment_hold_pieces SET detached_at = now()`); err != nil {
		t.Fatal(err)
	}
	if n, err := s.FinishDrops(ctx); err != nil || n != 1 {
		t.Fatalf("%d finished: %v", n, err)
	}
	first(false, false)
	if n := count(t, s, `SELECT count(*) FROM pg_class WHERE relname = 'comment_holds_first'`); n != 0 {
		t.Fatal("its table is still there")
	}
}

// TestDeletedAfterItLeft: a deletion of a comment that has left is kept in its
// rank, whether it has one or not, and later counts don't bring it back; the
// comment itself coming again does.
func TestDeletedAfterItLeft(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	s.CommentShare, s.CommentTop, s.ShortHolds, s.HoldsGo = 0.000001, 1, true, true
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	ids := []string{"fb:comment:1", "fb:comment:2"}
	ranks := func(id string, score int64, when time.Time) {
		t.Helper()
		if _, err := s.UpsertCommentCounts(ctx, []core.CommentCounts{{ContentID: id, PostID: "fb:post:1", Platform: "facebook", Score: score, ObservedAt: when}}); err != nil {
			t.Fatal(err)
		}
	}
	ranks(ids[0], 7, at)
	for _, id := range ids {
		it := comment(id, "", at.Add(time.Minute), "u1")
		it.Status = core.StatusDeleted
		if _, err := s.Ingest(ctx, []*core.Item{it}, plan); err != nil {
			t.Fatal(err)
		}
		ranks(id, 90, at.Add(2*time.Minute))
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.comment_ranks WHERE score = -1`); n != 2 {
		t.Fatalf("%d known as deleted, want 2", n)
	}
	if run, err := s.RankComments(ctx, 1, 1, 100, plan); err != nil || run.Fetch != 0 {
		t.Fatalf("ranked: %+v, %v", run, err)
	}
	back := counted(comment(ids[0], "رجع", at.Add(3*time.Minute), "u1"), 5)
	if _, err := s.Ingest(ctx, []*core.Item{back}, plan); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT score FROM analysis.comment_ranks WHERE content_id = $1`, ids[0]); n != 5 {
		t.Fatalf("score %d after it came again, want 5", n)
	}
}

// TestCameBefore: a comment that has left is still known to have come before,
// from the comment network, so the portal's names in it aren't counted twice.
func TestCameBefore(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	s.CommentShare, s.CommentTop, s.HoldsGo, s.AudienceEdges, s.AudienceKeepDays = 0.000001, 1, true, true, 35
	it := comment("fb:comment:1", "نص", time.Now().UTC().Truncate(time.Second), "u1")
	it.AuthorID = "fb:account:9"
	if _, err := s.Ingest(ctx, []*core.Item{it}, plan); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `DELETE FROM analysis.comment_holds`); err != nil {
		t.Fatal(err)
	}
	for _, goes := range []bool{true, false} {
		s.HoldsGo = goes
		if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
			b := &nameBatch{s: s, tx: tx, ids: []string{"fb:comment:1", "fb:comment:2"}}
			for id, want := range map[string]bool{"fb:comment:1": goes, "fb:comment:2": false} {
				if got, err := b.isHeld(ctx, id); err != nil || got != want {
					t.Errorf("comments leave %v, %s: came before %v, want %v (%v)", goes, id, got, want, err)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// TestAloneOnHolds: one at a time, and the next gets its turn once the first
// has ended, also by an error.
func TestAloneOnHolds(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	failed := errors.New("failed")
	for range 2 {
		ran, err := s.AloneOnHolds(ctx, func() error {
			if again, err := s.AloneOnHolds(ctx, func() error { t.Error("two at once"); return nil }); again || err != nil {
				t.Errorf("a second one: %v, %v", again, err)
			}
			return failed
		})
		if !ran || !errors.Is(err, failed) {
			t.Fatalf("ran %v, %v", ran, err)
		}
	}
}
