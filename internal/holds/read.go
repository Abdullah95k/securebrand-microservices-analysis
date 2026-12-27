package holds

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

const (
	// leaveBatch is how many comments leave in one transaction.
	leaveBatch = 5000
	// stint is how long one run goes on, so that the held comments get their
	// turn; the next run goes on where it stopped.
	stint = 5 * time.Minute
	// recent is how new a comment is for its lack in ClickHouse to say
	// something about ClickHouse as it is now.
	recent = 72 * time.Hour
	// forgetBatch is how many comments that left long ago are forgotten at a
	// time.
	forgetBatch = 50_000
)

// Leave goes over the comments that were read and, with DropRead, takes those
// away that ClickHouse is proven to have, and their readings too, each looked
// up right before. One it lacks stays, and is looked up again in the next pass.
func (j *Job) Leave(ctx context.Context) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, err := j.Store.AloneOnHolds(ctx, func() error { return j.leave(ctx) })
	return errors.Join(err, j.passState(ctx))
}

// passState says when the last whole pass began and how much ClickHouse lacked.
func (j *Job) passState(ctx context.Context) error {
	since, open, err := j.Store.ReadPassState(ctx)
	if err != nil {
		return err
	}
	age := 0.0
	if !since.IsZero() {
		age = j.Now().Sub(since).Seconds()
	}
	ametrics.ReadPassAge.Set(age)
	ametrics.ReadOpenShare.Set(open)
	return nil
}

func (j *Job) leave(ctx context.Context) error {
	p, err := j.Store.OpenReadPass(ctx, j.Now(), j.Counted)
	if err != nil || p == nil {
		return err
	}
	for began := time.Now(); time.Since(began) < stint; {
		more, err := j.readBatch(ctx, p)
		if err != nil || !more {
			return err
		}
	}
	return nil
}

// readBatch looks up the next comments of the pass. more is false when it has
// ended, or the hour's rows are used up.
func (j *Job) readBatch(ctx context.Context, p *store.ReadPass) (more bool, err error) {
	now := j.Now()
	cs, last, err := j.Store.ReadComments(ctx, p.After, batch, now.Add(-j.Keep), j.Counted)
	if err != nil {
		return false, err
	}
	if last == "" {
		return false, j.endPass(ctx, p)
	}
	there, ok, err := j.prove(ctx, cs, p, now)
	if err != nil || !ok {
		return false, err
	}
	for j.DropRead && len(there) > 0 {
		some := there[:min(len(there), leaveBatch)]
		gone, err := j.Store.LeaveComments(ctx, some, now)
		if err != nil {
			return false, err
		}
		p.Gone += gone
		ametrics.ReadLeft.WithLabelValues().Add(float64(gone))
		there = there[len(some):]
	}
	p.After = last
	return true, j.Store.SaveReadPass(ctx, *p, nil)
}

// prove looks comments up and gives those that ClickHouse has with their
// readings; ok is false when the hour's rows don't suffice.
func (j *Job) prove(ctx context.Context, cs []store.ReadComment, p *store.ReadPass, now time.Time) (there []store.ReadComment, ok bool, err error) {
	if len(cs) == 0 {
		return nil, true, nil
	}
	db, err := j.archive(ctx)
	if err != nil {
		return nil, false, err
	}
	var ids, read []string
	comments := archive.Window{From: cs[0].Observed(), Until: now.AddDate(0, 0, 1)}
	readings := archive.Window{From: now, Until: comments.Until}
	for _, c := range cs {
		ids = append(ids, c.ID)
		if at := c.Observed(); at.Before(comments.From) {
			comments.From = at
		}
		if c.Read {
			read = append(read, c.ID)
			if c.AnalyzedAt.Before(readings.From) {
				readings.From = c.AnalyzedAt
			}
		}
	}
	var texts map[string]archive.StoredTexts
	var done map[string]archive.StoredReadings
	if ok, err = j.ask(func(rows uint64, n *atomic.Uint64) (err error) {
		texts, err = db.CommentTexts(ctx, ids, wholeDays(comments), rows, n)
		return err
	}); err != nil || !ok {
		return nil, false, err
	}
	if len(read) > 0 {
		if ok, err = j.ask(func(rows uint64, n *atomic.Uint64) (err error) {
			done, err = db.ReadingsByID(ctx, read, wholeDays(readings), rows, n)
			return err
		}); err != nil || !ok {
			return nil, false, err
		}
	}
	counts := map[string]int64{}
	for _, c := range cs {
		t, comment := texts[c.ID]
		comment = comment && (t.Has(c.Text) || t.Version > c.Version)
		r := done[c.ID]
		reading := !c.Read || r.Has(c.ReadingVersion, c.InputHash) || c.TakenOver && r.HasInput(c.InputHash)
		outcome := "there"
		switch {
		case !comment:
			outcome = "no_comment"
		case !reading:
			outcome = "no_reading"
		default:
			there = append(there, c)
		}
		counts[outcome]++
		if now.Sub(c.FirstSeen) < recent {
			p.Recent++
			if outcome != "there" {
				p.RecentOpen++
			}
		}
	}
	p.Comments += int64(len(cs))
	p.There, p.NoComment, p.NoReading = p.There+counts["there"], p.NoComment+counts["no_comment"], p.NoReading+counts["no_reading"]
	for outcome, n := range counts {
		ametrics.ReadChecked.WithLabelValues(outcome).Add(float64(n))
	}
	return there, true, nil
}

// ask puts a question to ClickHouse within the hour's rows; ok is false when
// they don't suffice.
func (j *Job) ask(q func(rows uint64, read *atomic.Uint64) error) (ok bool, err error) {
	left := j.left()
	if left == 0 {
		return false, nil
	}
	var read atomic.Uint64
	err = q(left, &read)
	j.used += read.Load()
	if errors.Is(err, archive.ErrTooManyRows) && left < j.Rows {
		j.used = j.Rows // the next hour has room for it
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("comments read: %w", err)
	}
	return true, nil
}

// wholeDays starts a window at the beginning of its first day.
func wholeDays(w archive.Window) archive.Window {
	w.From = w.From.UTC().Truncate(24 * time.Hour)
	return w
}

// endPass closes a pass and forgets the comments that left long ago.
func (j *Job) endPass(ctx context.Context, p *store.ReadPass) error {
	now := j.Now()
	for n := int64(forgetBatch); n == forgetBatch; {
		var err error
		if n, err = j.Store.ForgetLeft(ctx, now, forgetBatch); err != nil {
			return err
		}
	}
	if err := j.Store.SaveReadPass(ctx, *p, &now); err != nil {
		return err
	}
	slog.Info("analysis: a pass over the comments read has ended", "comments", p.Comments, "there", p.There, "no_comment", p.NoComment,
		"no_reading", p.NoReading, "gone", p.Gone)
	return nil
}
