package holds

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// Kept says whether an old comment stays on the list whatever ClickHouse has:
// for the page or post it is on, or for what its text names.
type Kept func(it *core.Item) (page, named bool)

// Waiting goes over the old comments that wait for a reading and, with
// SetAside, puts those back among the ones held unread that ClickHouse is
// proven to have, each looked up right before. Off, they are only counted. It
// does nothing in the hours of Rest.
func (j *Job) Waiting(ctx context.Context) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, err := j.Store.AloneOnHolds(ctx, func() error { return j.waiting(ctx) })
	return err
}

// rests says whether these are hours in which nothing of it runs.
func (j *Job) rests() bool {
	now := j.Now().In(j.Store.Loc)
	at := time.Duration(now.Hour())*time.Hour + time.Duration(now.Minute())*time.Minute + time.Duration(now.Second())*time.Second
	return at >= j.RestFrom && at < j.RestUntil
}

func (j *Job) waiting(ctx context.Context) error {
	if j.rests() {
		return nil
	}
	p, err := j.Store.OpenOldPass(ctx, j.Now(), j.SetAside)
	if err != nil || p == nil {
		return err
	}
	kept, err := j.Kept(ctx)
	if err != nil {
		return err
	}
	if kept == nil {
		slog.Info("analysis: the old comments waiting aren't looked at before the names clients follow are here")
		return nil
	}
	before, ended := *p, false
	for began := time.Now(); time.Since(began) < stint && !ended; {
		ok := false
		if ok, ended, err = j.waitingBatch(ctx, p, kept); err != nil || !ok {
			break
		}
	}
	if ended || *p != before {
		slog.Info("analysis: old comments waiting looked up in ClickHouse", "set_aside", p.SetAside, "ended", ended, "comments", p.Comments, "pages", p.Pages,
			"named", p.Named, "busy", p.Busy, "there", p.There, "other", p.Other, "missing", p.Missing, "moved", p.Moved)
	}
	return err
}

// waitingBatch looks at the next entries of the list. ok is false when it
// couldn't finish them: the hour's rows are used up, or the hours of rest have
// begun. The next run then begins with the same ones.
func (j *Job) waitingBatch(ctx context.Context, p *store.OldPass, kept Kept) (ok, ended bool, err error) {
	now := j.Now()
	cs, last, err := j.Store.OldUnread(ctx, p.After, batch)
	if err != nil {
		return false, false, err
	}
	if last == "" {
		return true, true, j.Store.SaveOldPass(ctx, *p, &now)
	}
	n := store.OldPass{Comments: int64(len(cs))}
	var ask []store.OldUnread
	var ids []string
	w := archive.Window{From: now, Until: now.AddDate(0, 0, 1)}
	for _, c := range cs {
		page, named := kept(&c.Item)
		switch {
		case page || c.Full:
			n.Pages++
		case named:
			n.Named++
		case c.Busy:
			n.Busy++
		default:
			ask, ids = append(ask, c), append(ids, c.Item.ContentID)
			if at := c.Observed(); at.Before(w.From) {
				w.From = at
			}
		}
	}
	var there []store.OldUnread
	if len(ask) > 0 {
		db, err := j.archive(ctx)
		if err != nil {
			return false, false, err
		}
		var texts map[string]archive.StoredTexts
		if ok, err := j.ask(func(rows uint64, read *atomic.Uint64) (err error) {
			texts, err = db.CommentTexts(ctx, ids, wholeDays(w), rows, read)
			return err
		}); err != nil || !ok {
			return false, false, err
		}
		for _, c := range ask {
			switch t, found := texts[c.Item.ContentID]; {
			case !found:
				n.Missing++
			case t.Has(c.Item.Text) || t.Version > c.Item.Version:
				n.There++
				there = append(there, c)
			default:
				n.Other++
			}
		}
	}
	for p.SetAside && len(there) > 0 {
		if j.rests() {
			return false, false, nil
		}
		some := there[:min(len(there), leaveBatch)]
		moved, err := j.Store.HoldOld(ctx, some, j.Now())
		if err != nil {
			return false, false, err
		}
		p.Moved += moved
		ametrics.OldSetAside.WithLabelValues().Add(float64(moved))
		if err := j.Store.SaveOldPass(ctx, *p, nil); err != nil {
			return false, false, err
		}
		there = there[len(some):]
		select {
		case <-ctx.Done():
			return false, false, ctx.Err()
		case <-time.After(j.Pause):
		}
	}
	for outcome, n := range map[string]int64{"page": n.Pages, "named": n.Named, "busy": n.Busy, "there": n.There, "other": n.Other, "missing": n.Missing} {
		ametrics.OldChecked.WithLabelValues(outcome).Add(float64(n))
	}
	p.Comments, p.Pages, p.Named, p.Busy = p.Comments+n.Comments, p.Pages+n.Pages, p.Named+n.Named, p.Busy+n.Busy
	p.There, p.Other, p.Missing, p.After = p.There+n.There, p.Other+n.Other, p.Missing+n.Missing, last
	return true, false, j.Store.SaveOldPass(ctx, *p, nil)
}
