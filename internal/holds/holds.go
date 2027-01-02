// Package holds lets comments leave the database once the platform's ClickHouse
// is proven to have them (docs/design/comments-kept.md): those held unread, and
// those read, with their readings. It fetches those that are to be read after
// all.
package holds

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

const (
	// recheck is how long a piece that couldn't go waits for its next lookup,
	// which starts from its first comment again.
	recheck = 3 * time.Hour
	// recheckOld is the same for the list from before the pieces, whose
	// lookup takes hours. One that was only counted, and may go by what was
	// found, doesn't wait.
	recheckOld = 24 * time.Hour
	// moveShare is the most of a piece that may be missing in ClickHouse, or
	// have another text there, for the rest to go and those to move to the
	// newest piece; moveLeast is allowed in any piece. With more of them
	// something is wrong there, and the piece stays as it is.
	moveShare = 0.05
	// moveBatch is how many of them move in one transaction, and moveMost how
	// many of a piece at all: a piece with more of them stays.
	moveBatch = 5000
	moveMost  = 500_000
	// fetchBatch is how many comments one round fetches at most, and
	// fetchDays how far back their records are looked for.
	fetchBatch = 2000
	fetchDays  = 90
)

// batch is how many comments one lookup asks for (a test lowers it).
// ClickHouse's table is sorted by ID, so a batch in the order of the IDs reads
// one stretch of it.
var batch = 50_000

// moveLeast is moveShare's floor (a test lowers it).
var moveLeast = 1000.0

// dropPauses are between the tries to take a piece out of the table.
var dropPauses = []time.Duration{0, 5 * time.Second, 20 * time.Second}

// Archive is the platform's ClickHouse (*archive.DB).
type Archive interface {
	CommentTexts(ctx context.Context, ids []string, w archive.Window, rows uint64, read *atomic.Uint64) (map[string]archive.StoredTexts, error)
	CommentsByID(ctx context.Context, ids []string, w archive.Window, rows uint64, read *atomic.Uint64) (map[string]archive.StoredComment, error)
	SampledComments(ctx context.Context, month time.Time, w archive.Window, platform, after string, share float64, n int, read *atomic.Uint64) ([]string, error)
	SetComments(ctx context.Context, month time.Time, w archive.Window, platform, after string, keys []string, n int, rows uint64, read *atomic.Uint64) ([]string, error)
	ReadingsByID(ctx context.Context, ids []string, w archive.Window, rows uint64, read *atomic.Uint64) (map[string]archive.StoredReadings, error)
}

// Job looks comments up in ClickHouse, and lets those go that it has.
type Job struct {
	Store *store.Store
	// Open connects to ClickHouse, at the first need of it. What it gives
	// connects again by itself when a connection is lost.
	Open func(context.Context) (Archive, error)
	// Keep is how long after its end a piece stays, and how long after it
	// came a comment that was read.
	Keep time.Duration
	// Drop: a piece that ClickHouse has goes. Off, each piece is looked up
	// once and only counted.
	Drop bool
	// DropOld: the list from before the pieces goes too once ClickHouse has
	// it (Old), after the first of the pieces has gone. Off, it is looked up
	// once and only counted.
	DropOld bool
	// DropRead: a comment that was read goes once ClickHouse has it and its
	// reading (Leave). Off, they are only counted.
	DropRead bool
	// Counted: a piece waits until the keyword discovery has counted its day,
	// and so does a comment that was read.
	Counted bool
	// BackSince is the day back to which older comments are read that the
	// sample takes in (Back); BackBelow: only while fewer comments wait for
	// their reading.
	BackSince time.Time
	BackBelow int
	// SetDays is how many days back the comments of the set read in full are
	// fetched that aren't here (Set); SetPays says whether its own money pays.
	SetDays int
	SetPays func(context.Context) (bool, error)
	// SetAside: an old comment that waits for a reading goes back to those held
	// unread once ClickHouse has it (Waiting). Off, they are only counted.
	// Pause is between two transactions of it, and from RestFrom to RestUntil
	// of each day (since its start) it doesn't run.
	SetAside            bool
	Pause               time.Duration
	RestFrom, RestUntil time.Duration
	// Kept gives what says which of them stay, as the lists are now; nil while
	// these aren't known.
	Kept func(context.Context) (Kept, error)
	// Rows is how many rows may be read in ClickHouse in an hour.
	Rows uint64
	// Plan is the pipeline's, for the comments fetched.
	Plan store.Planner
	Now  func() time.Time

	mu   sync.Mutex // one of the loops at a time
	db   Archive
	hour time.Time // of used
	used uint64
	at   *progress
	old  *progress // of the list from before the pieces
}

// progress is how far a piece's lookup has come. It goes on in the next run
// when an hour's rows are used up. Nothing new is written to a piece whose time
// is over, so what was looked up stays true.
type progress struct {
	piece time.Time
	after string
	n     store.PieceCheck
	// open are the comments ClickHouse doesn't have as they are here, every
	// one of them up to moveMost.
	open []string
	// goes: all is looked up, and what ClickHouse doesn't have has moved.
	goes bool
}

// archive gives the connection.
func (j *Job) archive(ctx context.Context) (Archive, error) {
	if j.db == nil {
		db, err := j.Open(ctx)
		if err != nil {
			return nil, err
		}
		j.db = db
	}
	return j.db, nil
}

// left is how many rows may still be read this hour.
func (j *Job) left() uint64 {
	if h := j.Now().Truncate(time.Hour); !h.Equal(j.hour) {
		j.hour, j.used = h, 0
	}
	return j.Rows - min(j.used, j.Rows)
}

// Check looks up the pieces whose time is over and, with Drop, drops those that
// ClickHouse has, the oldest first.
func (j *Job) Check(ctx context.Context) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, err := j.Store.AloneOnHolds(ctx, func() error { return j.check(ctx) })
	return errors.Join(err, j.late(ctx))
}

// late says how long the oldest piece has been due, whether or not its day has
// been counted: a count that stopped keeps every piece.
func (j *Job) late(ctx context.Context) error {
	if !j.Drop {
		return nil
	}
	now := j.Now()
	left, err := j.Store.EndedPieces(ctx, now.Add(-j.Keep), false)
	if err != nil {
		return err
	}
	late := 0.0
	if len(left) > 0 {
		late = now.Sub(left[0].End().Add(j.Keep)).Seconds()
	}
	ametrics.HeldPieceLate.Set(late)
	return nil
}

func (j *Job) check(ctx context.Context) error {
	now := j.Now()
	if j.Drop {
		if n, err := j.Store.FinishDrops(ctx); err != nil {
			return err
		} else if n > 0 {
			slog.Info("analysis: pieces of held comments dropped that a stopped run had left", "pieces", n)
		}
	}
	due, err := j.Store.EndedPieces(ctx, now.Add(-j.Keep), j.Counted)
	if err != nil {
		return err
	}
	for _, p := range due {
		if !p.Checked.IsZero() && (!j.Drop || now.Sub(p.Checked) < recheck) {
			continue
		}
		if done, err := j.piece(ctx, p.Start); err != nil || !done {
			return err
		}
	}
	return nil
}

// piece looks one piece up, and drops it if it may go. done is false when the
// hour's rows are used up before its end.
func (j *Job) piece(ctx context.Context, piece time.Time) (done bool, err error) {
	if j.at == nil || !j.at.piece.Equal(piece) {
		j.at = &progress{piece: piece}
	}
	pr := j.at
	if done, err := j.lookUp(ctx, pr, 0); err != nil || !done {
		return false, err
	}
	j.at = nil
	if err := j.settle(ctx, pr, j.Drop); err != nil || !pr.goes {
		return true, err
	}
	_, err = j.drop(ctx, pr)
	return true, err
}

// Old looks up the list from before the pieces and, with DropOld, lets it go as
// a piece goes. It has far more comments than a piece, so a run goes on for a
// stint only and the next one where it stopped; a restart begins again.
func (j *Job) Old(ctx context.Context) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, err := j.Store.AloneOnHolds(ctx, func() error { return j.oldList(ctx) })
	return err
}

func (j *Job) oldList(ctx context.Context) error {
	if j.old != nil && j.old.goes {
		return j.dropOld(ctx)
	}
	p, ready, err := j.Store.FirstPiece(ctx)
	if err != nil || p == nil {
		return err
	}
	drop := j.Drop && j.DropOld
	if drop && !ready || !p.Checked.IsZero() && (!drop || !enough(p.Found) && j.Now().Sub(p.Checked) < recheckOld) {
		return nil
	}
	if j.old == nil {
		j.old = &progress{piece: p.Start}
	}
	pr := j.old
	done, err := j.lookUp(ctx, pr, stint)
	if err != nil || !done {
		pr.log().Info("analysis: held comments looked up in ClickHouse so far")
		return err
	}
	if err := j.settle(ctx, pr, drop); err != nil {
		return err // and once more in the next run
	}
	return j.dropOld(ctx)
}

// dropOld drops the old list if it may go. When it is in use the next run tries
// again: what was looked up stays true.
func (j *Job) dropOld(ctx context.Context) error {
	if j.old.goes {
		dropped, err := j.drop(ctx, j.old)
		if err != nil && !errors.Is(err, store.ErrPieceChanged) || err == nil && !dropped {
			return err
		}
		j.old = nil
		return err
	}
	j.old = nil
	return nil
}

// lookUp looks a piece's comments up from where pr stands. done is false when
// the hour's rows, or the time it may take (0: any), are used up before its end.
func (j *Job) lookUp(ctx context.Context, pr *progress, most time.Duration) (done bool, err error) {
	db, err := j.archive(ctx)
	if err != nil {
		return false, err
	}
	for began := time.Now(); most == 0 || time.Since(began) < most; {
		held, err := j.Store.PieceComments(ctx, pr.piece, pr.after, batch)
		if err != nil {
			return false, err
		}
		if len(held) == 0 {
			return true, nil
		}
		left := j.left()
		if left == 0 {
			return false, nil
		}
		ids := make([]string, len(held))
		w := archive.Window{From: held[0].ObservedAt, Until: j.Now().AddDate(0, 0, 1)}
		for i, h := range held {
			ids[i] = h.ID
			if h.ObservedAt.Before(w.From) {
				w.From = h.ObservedAt
			}
		}
		w.From = w.From.UTC().Truncate(24 * time.Hour)
		var read atomic.Uint64
		found, err := db.CommentTexts(ctx, ids, w, left, &read)
		j.used += read.Load()
		if errors.Is(err, archive.ErrTooManyRows) && left < j.Rows {
			j.used = j.Rows // the next hour has room for it
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("held comments: %w", err)
		}
		pr.compare(held, found)
		pr.after = held[len(held)-1].ID
	}
	return false, nil
}

// compare counts a batch by what ClickHouse has of it.
func (pr *progress) compare(held []store.HeldText, found map[string]archive.StoredTexts) {
	for _, h := range held {
		pr.n.Comments++
		c, ok := found[h.ID]
		switch {
		case ok && c.Has(h.Text):
			pr.n.Same++
			continue
		case ok && c.Version > h.Version:
			pr.n.Newer++
			continue
		case ok:
			pr.n.Other++
		default:
			pr.n.Missing++
		}
		if len(pr.open) < moveMost {
			pr.open = append(pr.open, h.ID)
		}
	}
}

// enough reports whether ClickHouse has enough of a piece for it to go.
func enough(n store.PieceCheck) bool {
	bad := n.Other + n.Missing
	return float64(bad) <= max(moveLeast, moveShare*float64(n.Comments)) && bad <= moveMost
}

// settle keeps what a piece's lookup found and, with drop, moves the comments
// ClickHouse doesn't have and says whether the piece may go.
func (j *Job) settle(ctx context.Context, pr *progress, drop bool) error {
	n := &pr.n
	for outcome, c := range map[string]int64{"same": n.Same, "newer": n.Newer, "other": n.Other, "missing": n.Missing} {
		ametrics.HeldChecked.WithLabelValues(outcome).Add(float64(c))
	}
	stays := !enough(*n)
	if drop && !stays {
		for ids := pr.open; len(ids) > 0; {
			some := ids[:min(len(ids), moveBatch)]
			moved, err := j.Store.MoveHeld(ctx, pr.piece, some, j.Now())
			if err != nil {
				return err
			}
			n.Moved += moved
			ids = ids[len(some):]
		}
	}
	if err := j.Store.PieceChecked(ctx, pr.piece, *n); err != nil {
		return err
	}
	pr.goes = drop && !stays
	switch {
	case stays:
		pr.log().Warn("analysis: ClickHouse doesn't have enough of a piece's held comments; it stays")
	case !drop:
		pr.log().Info("analysis: held comments looked up in ClickHouse")
	}
	return nil
}

// log names a piece and what its lookup found.
func (pr *progress) log() *slog.Logger {
	name := pr.piece.Format(time.RFC3339)
	if pr.piece.Equal(store.HoldsFirst) {
		name = "the old list"
	}
	return slog.With("piece", name, "comments", pr.n.Comments, "same", pr.n.Same, "newer", pr.n.Newer,
		"other", pr.n.Other, "missing", pr.n.Missing, "moved", pr.n.Moved)
}

// drop drops a piece that may go; false: it is in use now.
func (j *Job) drop(ctx context.Context, pr *progress) (done bool, err error) {
	for _, pause := range dropPauses {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(pause):
		}
		dropped, busy, err := j.Store.DropPiece(ctx, pr.piece, j.Now())
		if err != nil {
			return false, err
		}
		if !busy {
			ametrics.HeldDropped.WithLabelValues().Add(float64(dropped))
			pr.log().Info("analysis: held comments dropped, ClickHouse has them", "dropped", dropped)
			return true, nil
		}
	}
	pr.log().Info("analysis: a piece of held comments is in use; it goes later")
	return false, nil
}

// Fetch has the comments read that are among their post's top ones but have
// left.
func (j *Job) Fetch(ctx context.Context) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	ids, err := j.Store.DueFetches(ctx, fetchBatch)
	left := j.left()
	if err != nil || len(ids) == 0 || left == 0 {
		return err
	}
	db, err := j.archive(ctx)
	if err != nil {
		return err
	}
	now := j.Now()
	var read atomic.Uint64
	found, err := db.CommentsByID(ctx, ids, archive.Window{From: now.AddDate(0, 0, -fetchDays), Until: now.AddDate(0, 0, 1)}, left, &read)
	j.used += read.Load()
	if errors.Is(err, archive.ErrTooManyRows) && left < j.Rows {
		j.used = j.Rows
		return nil
	}
	if err != nil {
		return fmt.Errorf("comments to fetch: %w", err)
	}
	var items []*core.Item
	var missed []string
	for _, id := range ids {
		if c, ok := found[id]; ok && c.Item != nil {
			items = append(items, c.Item)
		} else {
			missed = append(missed, id)
		}
	}
	if err := j.Store.FetchesMissed(ctx, missed); err != nil {
		return err
	}
	counts, err := j.Store.ReadFetched(ctx, items, core.ReadTop, j.Plan)
	if err != nil {
		return err
	}
	countReads(counts)
	ametrics.HeldFetched.WithLabelValues("found").Add(float64(len(items)))
	ametrics.HeldFetched.WithLabelValues("missing").Add(float64(len(missed)))
	slog.Info("analysis: comments fetched from ClickHouse to be read", "found", len(items), "missing", len(missed))
	return nil
}

// countReads counts the comments read, by platform and reason.
func countReads(counts map[string]map[string]int) {
	for platform, reasons := range counts {
		for reason, n := range reasons {
			if n > 0 {
				ametrics.CommentReads.WithLabelValues(platform, reason).Add(float64(n))
			}
		}
	}
}
