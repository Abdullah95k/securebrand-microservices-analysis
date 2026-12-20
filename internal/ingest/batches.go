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
			cl.AllowRebalance()
			continue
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
		cl.AllowRebalance()
	}
}
