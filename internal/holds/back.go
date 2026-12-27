package holds

import (
	"context"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// platforms are the codes in the comments' IDs, in the order of the search.
var platforms = []string{"fb", "ig", "tt", "yt"}

// backBatch is how many older comments are looked up at a time (a test lowers
// it).
var backBatch = fetchBatch

// Back has the older comments read that the sample takes in but that were never
// read: those from before its share went up. It looks for them in ClickHouse
// from this month back to BackSince, once for each share, and hands them to the
// reading as part of the sample, only while fewer than BackBelow comments wait.
func (j *Job) Back(ctx context.Context) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, err := j.Store.AloneOnHolds(ctx, func() error { return j.back(ctx) })
	return err
}

func (j *Job) back(ctx context.Context) error {
	b, err := j.Store.OpenReadBack(ctx, j.Store.CommentShare, j.BackSince, j.Now())
	if err != nil || b.Done {
		return err
	}
	before := b
	for began := time.Now(); time.Since(began) < stint && !b.Done; {
		if full, err := j.Store.CommentsWait(ctx, j.BackBelow); err != nil || full {
			return err
		}
		ok, err := j.backBatch(ctx, &b)
		if err != nil || !ok {
			return err
		}
		if err := j.Store.SaveReadBack(ctx, b); err != nil {
			return err
		}
	}
	if b.Done || b.Looked > before.Looked {
		slog.Info("analysis: older comments of the sample looked for in ClickHouse", "month", b.Month.Format("2006-01"), "platform", b.Platform,
			"looked", b.Looked, "known", b.Known, "missing", b.Missing, "read", b.Read, "done", b.Done)
	}
	return nil
}

// backBatch looks up the search's next comments and has those read that never
// were. ok is false when the hour's rows don't suffice; the next run then
// begins with the same ones.
func (j *Job) backBatch(ctx context.Context, b *store.ReadBack) (ok bool, err error) {
	if b.Platform == "" { // a new search
		b.Platform = platforms[0]
	}
	db, err := j.archive(ctx)
	if err != nil {
		return false, err
	}
	now := j.Now()
	w := archive.Window{From: b.Since, Until: now.AddDate(0, 0, 1)}
	var ids, unread []string
	if ok, err := j.ask(func(_ uint64, n *atomic.Uint64) (err error) {
		ids, err = db.SampledComments(ctx, b.Month, w, b.Platform, b.After, b.Share, backBatch, n)
		return err
	}); err != nil || !ok {
		return false, err
	}
	if len(ids) > 0 {
		if unread, err = j.Store.NotRead(ctx, ids); err != nil {
			return false, err
		}
	}
	if len(unread) > 0 { // read once, and forgotten here since
		var readings map[string]archive.StoredReadings
		if ok, err := j.ask(func(rows uint64, n *atomic.Uint64) (err error) {
			readings, err = db.ReadingsByID(ctx, unread, archive.Window{From: w.From.AddDate(0, 0, -fetchDays), Until: w.Until}, rows, n)
			return err
		}); err != nil || !ok {
			return false, err
		}
		unread = slices.DeleteFunc(unread, func(id string) bool { _, read := readings[id]; return read })
	}
	var items []*core.Item
	if len(unread) > 0 {
		var found map[string]archive.StoredComment
		if ok, err := j.ask(func(rows uint64, n *atomic.Uint64) (err error) {
			found, err = db.CommentsByID(ctx, unread, w, rows, n)
			return err
		}); err != nil || !ok {
			return false, err
		}
		for _, id := range unread {
			if c := found[id]; c.Item != nil {
				items = append(items, c.Item)
			}
		}
	}
	if len(items) > 0 {
		counts, err := j.Store.ReadFetched(ctx, items, core.ReadSample, j.Plan)
		if err != nil {
			return false, err
		}
		countReads(counts)
	}
	for outcome, n := range map[string]int{"known": len(ids) - len(unread), "missing": len(unread) - len(items), "read": len(items)} {
		ametrics.ReadBack.WithLabelValues(outcome).Add(float64(n))
	}
	b.Looked, b.Known = b.Looked+int64(len(ids)), b.Known+int64(len(ids)-len(unread))
	b.Missing, b.Read = b.Missing+int64(len(unread)-len(items)), b.Read+int64(len(items))
	if len(ids) == backBatch {
		b.After = ids[len(ids)-1]
		return true, nil
	}
	further(b)
	return true, nil
}

// further takes a search that has seen all of a platform's month to the next
// platform, or to the month before; it is done with the month of its day.
func further(b *store.ReadBack) {
	b.After = ""
	if i := slices.Index(platforms, b.Platform) + 1; i < len(platforms) {
		b.Platform = platforms[i]
		return
	}
	if !b.Month.After(b.Since) {
		b.Done = true
		return
	}
	b.Month, b.Platform = b.Month.AddDate(0, -1, 0), platforms[0]
}
