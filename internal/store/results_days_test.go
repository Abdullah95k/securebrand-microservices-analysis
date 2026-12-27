package store

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// TestWriteResultsDays: requests stored at the same time, whose items are of
// the same days in another order, don't stop each other (a deadlock: 5 of
// 2,159 results of the batches of 27 Dec, 01:47, each stored 10 minutes
// later), and each of their days is counted again.
func TestWriteResultsDays(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	const writers, requests, days = 4, 12, 8
	first := time.Date(2026, 7, 1, 9, 0, 0, 0, time.UTC)
	var all []*core.Item
	work := make([][][]ItemResult, writers)
	for w := range writers {
		for r := range requests {
			var rs []ItemResult
			for d := range days {
				it := &core.Item{ContentID: fmt.Sprintf("fb:comment:%d", 1_000_000+w*10_000+r*100+d), Platform: "facebook", Kind: core.KindComment,
					SourceID: "fb:page:1", Text: fmt.Sprint("نص ", w, r, d), CreatedAt: first.AddDate(0, 0, d)}
				all = append(all, it)
				rs = append(rs, ItemResult{Item: *it, Route: core.RouteComment, InputHash: it.InputHash(),
					Result: core.Result{Lang: "ar", Sentiment: "neutral", Topics: []string{"services.internet"}},
					Prov:   core.Provenance{Provider: "p", Model: "m", AnalyzedAt: first}})
			}
			if w%2 == 1 {
				slices.Reverse(rs)
			}
			work[w] = append(work[w], rs)
		}
	}
	if _, err := s.Ingest(ctx, all, plan); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `DELETE FROM analysis.rollup_dirty`); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for _, reqs := range work {
		wg.Go(func() {
			for _, rs := range reqs {
				if st, err := s.WriteResults(ctx, rs, RequestOutcome{}); err != nil || st.Written != days {
					t.Errorf("%+v, %v", st, err)
				}
			}
		})
	}
	wg.Wait()
	var n int
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.rollup_dirty`).Scan(&n); err != nil || n != days {
		t.Errorf("%d days to count again, want %d (%v)", n, days, err)
	}
}
