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

// setBatch is how many comments of the set are looked up at a time (a test
// lowers it).
var setBatch = fetchBatch

// Set fetches the comments of the set read in full that nobody has read and that
// aren't here (analysis.comments.full.fetch): once for each of its accounts and
// posts, from this month back to SetDays ago. They go into the queue for the
// set's own money, only while that pays and the queue has room, and leave half of
// the hour's rows to the pieces. Counts only in the log: the set is confidential.
func (j *Job) Set(ctx context.Context) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, err := j.Store.AloneOnHolds(ctx, func() error { return j.set(ctx) })
	return err
}

func (j *Job) set(ctx context.Context) error {
	var last *store.FullFetch
	looked := int64(0)
	defer func() {
		if looked > 0 {
			logSet(last)
		}
	}()
	for began := time.Now(); time.Since(began) < stint; {
		if pays, err := j.SetPays(ctx); err != nil || !pays {
			return err
		}
		now := j.Now()
		f, err := j.Store.OpenFullFetch(ctx, now.AddDate(0, 0, -j.SetDays), now)
		if err != nil || f == nil {
			return err
		}
		room, err := j.Store.FullRoom(ctx)
		if err != nil || room <= 0 || j.left() < j.Rows/2 {
			return err
		}
		before := f.Looked
		if ok, err := j.setBatch(ctx, f, min(room, setBatch)); err != nil || !ok {
			return err
		}
		if err := j.Store.SaveFullFetch(ctx, f); err != nil {
			return err
		}
		if last, looked = f, looked+f.Looked-before; f.Done {
			logSet(f)
			looked = 0
		}
	}
	return nil
}

func logSet(f *store.FullFetch) {
	slog.Info("analysis: set read in full: comments that aren't here looked for in ClickHouse", "accounts_and_posts", len(f.Keys),
		"month", f.Month.Format("2006-01"), "platform", f.Platform, "looked", f.Looked, "known", f.Known, "missing", f.Missing, "read", f.Read, "done", f.Done)
}

// setBatch looks up the search's next comments, n at most, and puts those in the
// queue that were never read. ok is false when the hour's rows don't suffice;
// the next run then begins with the same ones.
func (j *Job) setBatch(ctx context.Context, f *store.FullFetch, n int) (ok bool, err error) {
	if f.Platform == "" { // a new search
		f.Platform = platforms[0]
	}
	var keys []string
	for _, k := range f.Keys {
		if core.PlatformCode(k) == f.Platform {
			keys = append(keys, core.AccountForms(k)...) // a post's ID as it is
		}
	}
	var ids []string
	if len(keys) > 0 {
		db, err := j.archive(ctx)
		if err != nil {
			return false, err
		}
		w := archive.Window{From: f.Since, Until: j.Now().AddDate(0, 0, 1)}
		if ok, err := j.ask(func(rows uint64, read *atomic.Uint64) (err error) {
			ids, err = db.SetComments(ctx, f.Month, w, f.Platform, f.After, keys, n, rows, read)
			return err
		}); err != nil || !ok {
			return false, err
		}
		items, unread, ok, err := j.neverRead(ctx, db, ids, w)
		if err != nil || !ok {
			return false, err
		}
		if len(items) > 0 {
			counts, err := j.Store.ReadFullFetched(ctx, items, j.Plan)
			if err != nil {
				return false, err
			}
			countReads(counts)
			ametrics.FullQueued.WithLabelValues("clickhouse").Add(float64(len(items)))
		}
		f.Looked, f.Known = f.Looked+int64(len(ids)), f.Known+int64(len(ids)-unread)
		f.Missing, f.Read = f.Missing+int64(unread-len(items)), f.Read+int64(len(items))
	}
	if len(keys) > 0 && len(ids) == n {
		f.After = ids[n-1]
		return true, nil
	}
	f.After = ""
	f.Month, f.Platform, f.Done = further(f.Month, f.Platform, f.Since)
	return true, nil
}
