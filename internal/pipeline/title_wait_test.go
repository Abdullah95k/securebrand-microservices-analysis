package pipeline_test

import (
	"context"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
)

// TestTitleWait (batch.title_wait): a new YouTube post that came with its title
// alone waits for its description and is read once, with it. Without one it is
// read when its time is over.
func TestTitleWait(t *testing.T) {
	e := setup(t, func(c *config.Analysis) {
		c.Batch.TitleWait, c.Grouping.PostShortChars, c.Urgent.HotAccounts = 20*time.Minute, 0, []string{"yt:channel:hot"}
	})
	ctx := context.Background()
	requests := 0
	e.primary.Fail = func(provider.Request) error { requests++; return nil }
	video := func(n, text string, titleOnly bool) *core.Item {
		it := post()
		it.ContentID, it.Platform, it.SourceID, it.SourceName = "yt:post:"+n, "youtube", "yt:channel:1", "قناة"
		it.Text, it.TitleOnly = text, titleOnly
		return it
	}
	round := func(what string, sent, left int) {
		t.Helper()
		requests = 0
		for _, step := range []func(context.Context) error{e.p.SubmitBatches, e.p.PollBatches} {
			if err := step(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if n := e.count(t, `SELECT count(*) FROM analysis.analysis_queue`); requests != sent || n != left {
			t.Fatalf("%s: %d requests, %d still in the list, want %d and %d", what, requests, n, sent, left)
		}
	}
	e.ingest(t, video("1", "عنوان الفيديو", true))
	round("off", 1, 0)

	e.s.TitleWait = 20 * time.Minute
	e.ingest(t, video("2", "عنوان ثاني", true), video("3", "عنوان ثالث", true))
	if n := e.count(t, `SELECT count(*) FROM analysis.analysis_queue WHERE not_before BETWEEN now() + interval '19 minutes' AND now() + interval '20 minutes'`); n != 2 {
		t.Fatalf("%d wait 20 minutes, want both", n)
	}
	e.ingest(t, video("2", "عنوان ثاني", true)) // sent again, nothing new
	round("waiting", 0, 2)
	later := video("2", "عنوان ثاني\n\nوصف طويل للفيديو", false)
	later.Version = 2
	e.ingest(t, later)
	round("the description came", 1, 1)
	if _, err := e.s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET not_before = now()`); err != nil {
		t.Fatal(err)
	}
	round("none came", 1, 0)
	if n := e.count(t, `SELECT count(*) FROM analysis.analyses WHERE content_id IN ('yt:post:2', 'yt:post:3')`); n != 2 {
		t.Errorf("%d readings of two videos", n)
	}

	// An edit never waits, here another title for a video read already.
	again := video("3", "عنوان ثالث معدل", true)
	again.Version = 2
	e.ingest(t, again)
	round("another title", 1, 0)

	// Nothing else waits: with a description, old, of a hot account (read at once,
	// in real time), or naming a brand that a client follows.
	old, hot := video("5", "عنوان قديم", true), video("6", "عنوان عاجل", true)
	old.Backfill, hot.SourceID = true, "yt:channel:hot"
	e.ingest(t, video("4", "عنوان\n\nوصف", false), old, hot)
	e.p.SetEntities(entities.New([]entities.Entity{{ID: "zain", Name: "Zain", Type: "brand", Tracked: true}}, []entities.Alias{{EntityID: "zain", Alias: "زين العراق"}}, nil))
	e.p.Cfg.Urgent.TrackedEntities = false // or it would be read in real time
	e.ingest(t, video("7", "عرض زين العراق", true))
	if n := e.count(t, `SELECT count(*) FROM analysis.analysis_queue WHERE not_before > now()`); n != 0 {
		t.Errorf("%d wait that shouldn't", n)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.analysis_queue`); n != 4 {
		t.Errorf("%d in the list, want 4", n)
	}
}
