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
	var ids []string
	if ok, err := j.ask(func(_ uint64, n *atomic.Uint64) (err error) {
		ids, err = db.SampledComments(ctx, b.Month, w, b.Platform, b.After, b.Share, backBatch, n)
		return err
	}); err != nil || !ok {
		return false, err
	}
	items, unread, ok, err := j.neverRead(ctx, db, ids, w)
	if err != nil || !ok {
		return false, err
	}
	if len(items) > 0 {
		counts, err := j.Store.ReadFetched(ctx, items, core.ReadSample, j.Plan)
		if err != nil {
			return false, err
		}
		countReads(counts)
	}
	for outcome, n := range map[string]int{"known": len(ids) - unread, "missing": unread - len(items), "read": len(items)} {
		ametrics.ReadBack.WithLabelValues(outcome).Add(float64(n))
	}
	b.Looked, b.Known = b.Looked+int64(len(ids)), b.Known+int64(len(ids)-unread)
	b.Missing, b.Read = b.Missing+int64(unread-len(items)), b.Read+int64(len(items))
	if len(ids) == backBatch {
		b.After = ids[len(ids)-1]
		return true, nil
	}
	b.After = ""
	b.Month, b.Platform, b.Done = further(b.Month, b.Platform, b.Since)
	return true, nil
}

// neverRead fetches those of the comments with these IDs from ClickHouse that
// were never read, neither here nor, forgotten here since, by a reading there,
// out of records observed in the window. unread counts them with those that
// ClickHouse no longer has. ok is false when the hour's rows don't suffice.
func (j *Job) neverRead(ctx context.Context, db Archive, ids []string, w archive.Window) (items []*core.Item, unread int, ok bool, err error) {
	if len(ids) == 0 {
		return nil, 0, true, nil
	}
	left, err := j.Store.NotRead(ctx, ids)
	if err != nil {
		return nil, 0, false, err
	}
	if len(left) > 0 {
		var readings map[string]archive.StoredReadings
		if ok, err := j.ask(func(rows uint64, n *atomic.Uint64) (err error) {
			readings, err = db.ReadingsByID(ctx, left, archive.Window{From: w.From.AddDate(0, 0, -fetchDays), Until: w.Until}, rows, n)
			return err
		}); err != nil || !ok {
			return nil, 0, false, err
		}
		left = slices.DeleteFunc(left, func(id string) bool { _, read := readings[id]; return read })
	}
	if len(left) > 0 {
		var found map[string]archive.StoredComment
		if ok, err := j.ask(func(rows uint64, n *atomic.Uint64) (err error) {
			found, err = db.CommentsByID(ctx, left, w, rows, n)
			return err
		}); err != nil || !ok {
			return nil, 0, false, err
		}
		for _, id := range left {
			if c := found[id]; c.Item != nil {
				items = append(items, c.Item)
			}
		}
	}
	return items, len(left), true, nil
}

// further gives where a search goes on that has seen all of a platform's month:
// the next platform, or the month before. It is done with the month of since.
func further(month time.Time, platform string, since time.Time) (time.Time, string, bool) {
	if i := slices.Index(platforms, platform) + 1; i < len(platforms) {
		return month, platforms[i], false
	}
	if !month.After(since) {
		return month, platform, true
	}
	return month.AddDate(0, -1, 0), platforms[0], false
}
