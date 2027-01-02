package app

import (
	"context"
	"log/slog"
	"maps"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// The set whose comments are all read (analysis.comments.full). Counts only in
// the log: the set is confidential.

const (
	// fullAgain is how often each account is looked at again: comments that
	// came as old ones and were drawn for the sample, or came while the set's
	// keys weren't loaded yet, are found then. A restart and a new key look at
	// once.
	fullAgain = 24 * time.Hour
	// fullLook is how long one run looks at accounts before it goes on to read.
	fullLook = 40 * time.Second
	// fullBatch is how many comments one step puts in the queue, and fullSteps
	// how many steps a run has.
	fullBatch = 2000
	fullSteps = 5
)

// fullRead gives the job that finds the set's older comments nobody has read
// and puts them in the queue for the set's own money.
func (a *App) fullRead() func(context.Context) error {
	looked := map[string]time.Time{} // account -> when it was last looked at
	var last map[string]bool         // the last run's accounts, and whether all of each counts
	paid := false
	return func(ctx context.Context) error {
		began := time.Now()
		since := began.AddDate(0, 0, -a.Cfg.Analysis.Comments.Full.Days)
		pays, err := a.Pipeline.Budget.LinePays(ctx, store.LineFull)
		if err != nil {
			return err
		}
		if pays && !paid {
			clear(looked) // those far back in the queue can move now
		}
		paid = pays
		sources, unknown, err := a.Store.FullSources(ctx)
		if err != nil {
			return err
		}
		here := map[string]bool{}
		for _, f := range sources {
			here[f.ID] = f.Whole
		}
		gone := last == nil // since the start it isn't known
		for id, whole := range last {
			now, ok := here[id]
			gone = gone || !ok || whole && !now
		}
		if gone {
			if n, err := a.Store.LeaveWaiting(ctx); err != nil {
				return err
			} else if n > 0 {
				slog.Info("analysis: set read in full: comments of pages that left it are off its list", "comments", n)
			}
			maps.DeleteFunc(looked, func(id string, _ time.Time) bool { _, ok := here[id]; return !ok }) // back later: looked at anew
		}
		last = here
		if n, err := a.Store.AgeFull(ctx, since); err != nil {
			return err
		} else if n > 0 {
			slog.Info("analysis: set read in full: comments too old by now are off its list, unread", "comments", n)
		}
		var sum store.FullSearch
		n, left, again := 0, 0, 0
		for i, f := range sources {
			if at := looked[f.ID]; !at.IsZero() && time.Since(at) < fullAgain && !f.At.After(at) {
				continue
			}
			start := time.Now()
			if n > 0 && start.Sub(began) > fullLook {
				left = len(sources) - i
				break
			}
			r, err := a.Store.SearchFull(ctx, f, since, pays)
			if err != nil {
				return err
			}
			if !r.Done {
				return nil // another pod is at it
			}
			if a.Cfg.Analysis.Comments.Full.Resend {
				sent, err := a.Store.ResendDrawn(ctx, f)
				again += sent
				if err != nil {
					return err
				}
			}
			looked[f.ID] = start
			n, sum.Aside, sum.Moved, sum.Raised = n+1, sum.Aside+r.Aside, sum.Moved+r.Moved, sum.Raised+r.Raised
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(time.Since(start)): // half of the time belongs to the others
			}
		}
		if n > 0 {
			ametrics.FullQueued.WithLabelValues("queue").Add(float64(sum.Moved))
			slog.Info("analysis: set read in full: looked for comments nobody has read", "accounts", n, "accounts_left", left,
				"posts_not_here", unknown, "found_set_aside", sum.Aside, "moved_in_queue", sum.Moved, "raised_before_sample", sum.Raised,
				"drawn_sent_again", again)
		}
		if pays {
			read := 0
			for range fullSteps {
				k, more, err := a.Store.ReadFull(ctx, fullBatch, a.Pipeline.Plan)
				read += k
				ametrics.FullQueued.WithLabelValues("aside").Add(float64(k))
				if err != nil {
					return err
				}
				if !more {
					break
				}
			}
			if read > 0 {
				slog.Info("analysis: set read in full: comments set aside put in the queue", "comments", read)
			}
		} else if back, err := a.Store.LeaveFull(ctx, fullBatch*fullSteps); err != nil {
			return err
		} else if back > 0 {
			slog.Info("analysis: set read in full: its own money is spent or off; its comments in the queue wait as other old ones do", "comments", back)
		}
		aside, queued, err := a.Store.FullWaiting(ctx)
		if err != nil {
			return err
		}
		ametrics.FullWaiting.WithLabelValues("aside").Set(float64(aside))
		ametrics.FullWaiting.WithLabelValues("queued").Set(float64(queued))
		return nil
	}
}
