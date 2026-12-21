package ingest

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

// runBatches polls cl (a consumer group with auto-commit off and
// rebalances blocked while polling) until ctx ends, hands each batch to
// handle, and commits the batch only once it is handled: a batch that
// fails is tried again every 5 seconds, so nothing is committed past a
// record not handled. It closes cl.
func runBatches(ctx context.Context, cl *kgo.Client, name string, handle func(context.Context, []*kgo.Record) error) error {
	return runBatchesBehind(ctx, cl, name, handle, nil)
}

// runBatchesBehind is runBatches that also tells behind, after each fetch
// and each batch committed, how many records of the fetched partitions are
// not handled yet (from the partitions' high watermarks; 0 after a fetch
// that found nothing new).
func runBatchesBehind(ctx context.Context, cl *kgo.Client, name string, handle func(context.Context, []*kgo.Record) error, behind func(int64)) error {
	defer cl.Close()
	for {
		f := cl.PollRecords(ctx, 100)
		if ctx.Err() != nil {
			cl.AllowRebalance()
			return nil
		}
		f.EachError(func(t string, p int32, err error) {
			if !errors.Is(err, context.Canceled) {
				slog.Warn(name+": fetch error", "topic", t, "partition", p, "err", err)
			}
		})
		recs := f.Records()
		if len(recs) == 0 {
			if behind != nil && f.Err() == nil {
				behind(0)
			}
			cl.AllowRebalance()
			continue
		}
		var hwm map[int32]int64
		if behind != nil {
			hwm = map[int32]int64{}
			f.EachPartition(func(p kgo.FetchTopicPartition) { hwm[p.Partition] = p.HighWatermark })
			behind(waiting(hwm, recs, false))
		}
		for {
			err := handle(ctx, recs)
			if err == nil {
				break
			}
			if ctx.Err() != nil {
				cl.AllowRebalance()
				return nil
			}
			slog.Error(name+": batch failed; retrying", "records", len(recs), "err", err)
			select {
			case <-ctx.Done():
				cl.AllowRebalance()
				return nil
			case <-time.After(5 * time.Second):
			}
		}
		if err := cl.CommitRecords(ctx, recs...); err != nil {
			slog.Warn(name+": commit failed", "err", err)
		}
		if behind != nil {
			behind(waiting(hwm, recs, true))
		}
		cl.AllowRebalance()
	}
}

// waiting counts the records of recs's partitions at or past the first of
// recs (handled false) or past the last of them (handled true), from the
// partitions' high watermarks.
func waiting(hwm map[int32]int64, recs []*kgo.Record, handled bool) int64 {
	next := map[int32]int64{}
	for _, r := range recs {
		o := r.Offset
		if handled {
			o++
		}
		if n, ok := next[r.Partition]; !ok || (handled && o > n) || (!handled && o < n) {
			next[r.Partition] = o
		}
	}
	var n int64
	for p, o := range next {
		if h, ok := hwm[p]; ok && h > o {
			n += h - o
		}
	}
	return n
}
