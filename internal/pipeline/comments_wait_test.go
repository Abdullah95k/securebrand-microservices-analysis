package pipeline_test

import (
	"context"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// TestCommentsWaitForCompany (batch.comments_wait): a new comment of the top
// or the sample waits for others of its post, and the first whose wait is
// over takes the rest along. One that names a brand, an old one and a post
// don't wait, nor do a post's comments once they fill a request.
func TestCommentsWaitForCompany(t *testing.T) {
	e := setup(t, func(c *config.Analysis) {
		c.Batch.CommentsWait, c.Grouping.MaxItems = 6*time.Hour, 4
	})
	ctx := context.Background()
	requests := 0
	e.primary.Fail = func(provider.Request) error { requests++; return nil }
	read := func(it *core.Item, reason string, priority int) {
		t.Helper()
		if _, err := e.s.Ingest(ctx, []*core.Item{it}, func(*core.Item) store.Plan {
			return store.Plan{Route: core.RouteComment, Lane: core.LaneBatch, Priority: priority, Read: reason}
		}); err != nil {
			t.Fatal(err)
		}
	}
	waiting := func() int {
		return e.count(t, `SELECT count(*) FROM analysis.analysis_queue WHERE not_before > now() + interval '5 hours'`)
	}
	round := func(sent, left int) {
		t.Helper()
		requests = 0
		if err := e.p.SubmitBatches(ctx); err != nil {
			t.Fatal(err)
		}
		if err := e.p.PollBatches(ctx); err != nil {
			t.Fatal(err)
		}
		if n := e.count(t, `SELECT count(*) FROM analysis.analysis_queue`); requests != sent || n != left {
			t.Fatalf("%d requests, %d still in the list, want %d and %d", requests, n, sent, left)
		}
	}
	// Off, nobody waits.
	read(comment(1, "تعليق أول"), core.ReadTop, core.PriorityNormal)
	if waiting() != 0 {
		t.Fatal("waits although it is off")
	}
	round(1, 0)

	e.s.CompanyWait = 6 * time.Hour
	read(comment(2, "تعليق ثاني"), core.ReadTop, core.PriorityNormal)
	read(comment(3, "تعليق ثالث"), core.ReadSample, core.PriorityBackground)
	if n := waiting(); n != 2 {
		t.Fatalf("%d wait, want the top one and the one of the sample", n)
	}
	round(0, 2)
	read(comment(4, "تعليق رابع"), core.ReadBrand, core.PriorityNormal)
	other := comment(5, "تعليق قديم")
	other.ThreadID, other.ParentID = "fb:post:2", "fb:post:2"
	read(other, core.ReadTop, core.PriorityHistory)
	short := post()
	short.ContentID = "fb:post:3"
	read(short, core.ReadPost, core.PriorityNormal)
	if n := waiting(); n != 2 {
		t.Fatalf("%d wait, want still 2", n)
	}
	// The one that names a brand takes the two of its post along.
	round(3, 0)

	// The first whose wait is over does too, but not one that failed and is
	// to be tried again later.
	for i, text := range []string{"واحد", "اثنين", "ثلاثة"} {
		read(comment(6+i, text), core.ReadTop, core.PriorityNormal)
	}
	for _, q := range []string{
		`UPDATE analysis.analysis_queue SET not_before = now() WHERE content_id = 'fb:comment:6'`,
		`UPDATE analysis.analysis_queue SET attempts = 1, last_error = 'expired' WHERE content_id = 'fb:comment:8'`,
	} {
		if _, err := e.s.DB.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	round(1, 1)

	// Three of a post wait; the fourth fills the request.
	for i, text := range []string{"أ أ أ", "ب ب ب", "ت ت ت", "ث ث ث"} {
		it := comment(1+i, text)
		it.ContentID += ":9"
		it.ThreadID, it.ParentID = "fb:post:9", "fb:post:9"
		read(it, core.ReadTop, core.PriorityNormal)
		if i == 2 {
			round(0, 4)
		}
	}
	round(1, 1)
}
