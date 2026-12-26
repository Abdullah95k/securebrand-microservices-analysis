package store

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// sampleTop is a store with one comment of the sample, of the contract, and
// what happens to it.
type sampleTop struct {
	t   *testing.T
	s   *Store
	ctx context.Context
	it  *core.Item
	at  time.Time
	n   int
}

func newSampleTop(t *testing.T) *sampleTop {
	t.Helper()
	x := &sampleTop{t: t, s: testStore(t), ctx: context.Background(), at: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
	x.s.CommentShare, x.s.CommentTop = 0.10, 3
	_, id := outOfSample("fb:comment:drawn", 0.10, 1)
	x.it = counted(comment(id, "تعليق في العينة", x.at, "u1"), 0)
	x.it.Version = 1
	if _, err := x.s.Ingest(x.ctx, []*core.Item{x.it}, plan); err != nil {
		t.Fatal(err)
	}
	x.it.ReadReason = core.ReadSample // as claimed
	return x
}

func (x *sampleTop) read() {
	x.t.Helper()
	it := *x.it
	if st, err := x.s.WriteResults(x.ctx, []ItemResult{{Item: it, Route: core.RouteComment, InputHash: it.InputHash(),
		Result: core.Result{Lang: "ar", Sentiment: "negative", Score: -0.7}, Prov: core.Provenance{Model: "m", AnalyzedAt: x.at}}},
		RequestOutcome{}); err != nil || st.Written != 1 {
		x.t.Fatalf("write %+v %v", st, err)
	}
}

func (x *sampleTop) climb() {
	x.t.Helper()
	x.n++
	if _, err := x.s.UpsertCommentCounts(x.ctx, []core.CommentCounts{{ContentID: x.it.ContentID, PostID: "fb:post:1", Platform: "facebook",
		Score: int64(50 + x.n), ObservedAt: x.at.Add(time.Duration(x.n) * time.Minute)}}); err != nil {
		x.t.Fatal(err)
	}
}

func (x *sampleTop) rank() RankRun {
	x.t.Helper()
	run, err := x.s.RankComments(x.ctx, 3, 1, 100, plan)
	if err != nil {
		x.t.Fatal(err)
	}
	return run
}

// sent are the reasons of the results published, in order, with their
// versions.
func (x *sampleTop) sent() (out []*analysisv1.ItemAnalysis, reasons string) {
	x.t.Helper()
	out = outboxOf(x.t, x.s, topics.AnalysisResult, func() *analysisv1.ItemAnalysis { return &analysisv1.ItemAnalysis{} })
	var rs []string
	for _, m := range out {
		rs = append(rs, m.GetReadReason())
	}
	return out, strings.Join(rs, " ")
}

// TestSampleCommentNowTop (contracts v1.19.1): a comment of the sample that
// climbs into its post's top after it was read goes out once more, with the
// reason top and a higher version, and isn't read again.
func TestSampleCommentNowTop(t *testing.T) {
	x := newSampleTop(t)
	x.read()
	first, reasons := x.sent()
	if reasons != "sample" {
		t.Fatalf("sent %q, want sample", reasons)
	}
	if run := x.rank(); run.Resent != 0 {
		t.Fatalf("sent again without a like: %+v", run)
	}
	// Sent on: what waits in the outbox is replaced, not added to.
	if _, err := x.s.DB.Exec(x.ctx, `DELETE FROM analysis.outbox`); err != nil {
		t.Fatal(err)
	}
	x.climb()
	if run := x.rank(); run.Resent != 1 || run.Raised != 0 {
		t.Fatalf("rank %+v, want one sent again", run)
	}
	second, reasons := x.sent()
	if reasons != "top" {
		t.Fatalf("sent again %q, want top", reasons)
	}
	a, b := first[0], second[0]
	if b.GetProvenance().GetAnalysisVersion() <= a.GetProvenance().GetAnalysisVersion() || b.GetContentId() != a.GetContentId() || b.GetSentiment().GetLabel() != a.GetSentiment().GetLabel() ||
		!b.GetProvenance().GetAnalyzedAt().AsTime().Equal(a.GetProvenance().GetAnalyzedAt().AsTime()) {
		t.Fatalf("sent again as\n%v\nafter\n%v", b, a)
	}
	for q, want := range map[string]int{
		`SELECT count(*) FROM analysis.analysis_queue`:                          0,
		`SELECT count(*) FROM analysis.content_items WHERE read_reason = 'top'`: 1,
		`SELECT count(*) FROM analysis.analyses WHERE is_current`:               1,
		`SELECT count(*) FROM analysis.comment_rank_todo`:                       0,
		`SELECT count(*) FROM analysis.content_index i JOIN analysis.analyses a ON a.content_id = i.content_id AND a.is_current AND a.version = i.analysis_version`: 1,
	} {
		if n := count(t, x.s, q); n != want {
			t.Errorf("%s: %d, want %d", q, n, want)
		}
	}
	// Counted once in the day's figures, although two versions are stored.
	rep, err := x.s.PlatformCounts(x.ctx, x.at.Add(-time.Hour), time.Hour, MediaWait{}, func(c string) string { return c })
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range rep.Platforms {
		if p.Analysed != 1 {
			t.Errorf("%s: %d analysed, want 1", p.Platform, p.Analysed)
		}
	}
	x.climb()
	if run := x.rank(); run.Resent != 0 {
		t.Fatalf("sent a third time: %+v", run)
	}
}

// TestSampleCommentTopWhileRead: one that climbs while its request is out is
// published once, with the reason top.
func TestSampleCommentTopWhileRead(t *testing.T) {
	x := newSampleTop(t)
	x.climb()
	if run := x.rank(); run.Raised != 1 || run.Resent != 0 {
		t.Fatalf("rank %+v, want it raised", run)
	}
	x.read() // claimed before, as sample
	if _, reasons := x.sent(); reasons != "top" {
		t.Fatalf("sent %q, want top once", reasons)
	}
}

// TestSampleCommentTopWhileWritten: one whose row another transaction holds
// (its result is being written) isn't waited for: its post is ranked again.
func TestSampleCommentTopWhileWritten(t *testing.T) {
	for _, read := range []bool{false, true} {
		x := newSampleTop(t)
		if read {
			x.read()
		}
		x.climb()
		tx, err := x.s.DB.Begin(x.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(x.ctx) //nolint:errcheck // a failed test lets the row go
		if _, err := tx.Exec(x.ctx, `SELECT 1 FROM analysis.content_index FOR UPDATE`); err != nil {
			t.Fatal(err)
		}
		if run := x.rank(); run.Raised+run.Resent != 0 {
			t.Fatalf("read %v: rank %+v while its row is held", read, run)
		}
		if n := count(t, x.s, `SELECT count(*) FROM analysis.comment_rank_todo`); n != 1 {
			t.Fatalf("read %v: %d posts to rank again, want 1", read, n)
		}
		if err := tx.Rollback(x.ctx); err != nil {
			t.Fatal(err)
		}
		if run := x.rank(); run.Raised+run.Resent != 1 {
			t.Fatalf("read %v: rank %+v, want it top now", read, run)
		}
	}
}

// TestSampleTopMigration: the posts with comments of the sample that had
// climbed before the update are ranked once.
func TestSampleTopMigration(t *testing.T) {
	x := newSampleTop(t)
	x.read()
	x.climb()
	if _, err := x.s.DB.Exec(x.ctx, `DELETE FROM analysis.comment_rank_todo`); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile("../../migrations/00070_sample_now_top.sql")
	if err != nil {
		t.Fatal(err)
	}
	up, _, _ := strings.Cut(string(b), "-- +goose Down")
	if _, err := x.s.DB.Exec(x.ctx, up); err != nil {
		t.Fatal(err)
	}
	if run := x.rank(); run.Posts != 1 || run.Resent != 1 {
		t.Fatalf("rank %+v, want its post, and it sent again", run)
	}
}
