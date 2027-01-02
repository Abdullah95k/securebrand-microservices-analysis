package pipeline_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// shown announces a picture of the post and stores what was read in it.
func (e *env) shown(t *testing.T, post, id, result string) {
	t.Helper()
	ctx := context.Background()
	if _, err := e.s.InsertMediaJobs(ctx, []*core.MediaJob{{MediaID: id, OwnerContentID: post, Platform: "facebook", SourceID: "fb:page:1", Kind: "image",
		Role: "content", Bucket: "b", Key: "k", DeleteAfter: time.Now().Add(72 * time.Hour), AckFormat: core.AckFB}}, "analysis"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.DB.Exec(ctx, `UPDATE analysis.media_jobs SET state = 'done' WHERE media_id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.DB.Exec(ctx, `INSERT INTO analysis.media_analyses (media_id, owner_content_id, platform, kind, analyzed_at, provider, model, prompt_version,
		taxonomy_version, description, result) VALUES ($1, $2, 'facebook', 'image', now(), 'fake', 'm', 'p5', 't1', $3::jsonb->>'description', $3::jsonb)`, id, post, result); err != nil {
		t.Fatal(err)
	}
}

func (e *env) round(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if err := e.p.SubmitBatches(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.p.PollBatches(ctx); err != nil {
		t.Fatal(err)
	}
}

// A post waits for its picture and is read with it. Two that had to be read
// without theirs are read once more when they come, if they can change
// something, and no more than the day's number; one without a word of its own
// is read for the first time.
func TestPostsReadWithTheirPictures(t *testing.T) {
	e := setup(t, func(cfg *config.Analysis) {
		cfg.Grouping.PostShortChars = 0
		cfg.MediaContext = config.MediaContext{Posts: true, MaxChars: 900, Wait: 4 * time.Hour, FirstWait: 30 * time.Minute, AgainDaily: 1, AgainWithin: 72 * time.Hour, WithoutText: true}
	})
	m := e.p.Cfg.MediaContext
	e.s.PostWait = store.PostWait{For: m.Wait, First: m.FirstWait, Late: m.AgainWithin, Again: true, NoText: true}
	ctx := context.Background()
	asked := map[string]int{}
	e.primary.Fail = func(req provider.Request) error {
		for _, w := range []string{"waited", "late1", "late2", "same"} {
			asked[w] += strings.Count(req.User, w)
		}
		if strings.Contains(req.User, "A poster.") {
			asked["poster"]++
		}
		return nil
	}
	long := " " + strings.Repeat("كلام طويل عن الخبر ", 8)
	var posts []*core.Item
	for _, n := range []string{"waited", "late1", "late2", "same", "silent"} {
		p := post()
		p.ContentID, p.Text, p.MediaIDs = "fb:post:"+n, n+long, []string{"m-" + n}
		if n == "silent" {
			p.Text = ""
		}
		posts = append(posts, p)
	}
	e.ingest(t, posts...)
	e.round(t)
	if len(asked) > 0 {
		t.Fatalf("read at once: %v", asked)
	}
	e.shown(t, "fb:post:waited", "m-waited", `{"description":"A bridge.","sentiment":"neutral","topics":["other"]}`)
	end := func() {
		t.Helper()
		if err := e.p.EndMediaWaits(ctx); err != nil {
			t.Fatal(err)
		}
		if err := e.p.ReadForMedia(ctx); err != nil {
			t.Fatal(err)
		}
		e.round(t)
	}
	end()
	if asked["waited"] != 1 || asked["late1"] != 0 {
		t.Fatalf("after its picture was read: %v", asked)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.analyses WHERE content_id = 'fb:post:waited' AND media_seen = 1`); n != 1 {
		t.Error("the reading doesn't say what it saw")
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.provider_requests WHERE media_seen = '{1}'`); n != 1 {
		t.Error("the request doesn't say what it held")
	}
	// The others' time is over.
	for _, q := range []string{`UPDATE analysis.media_waits SET since = since - interval '5 hours', until = until - interval '5 hours'`,
		`UPDATE analysis.analysis_queue SET not_before = not_before - interval '5 hours'`} {
		if _, err := e.s.DB.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	end()
	if asked["late1"] != 1 || asked["late2"] != 1 || asked["same"] != 1 || asked["poster"] != 0 {
		t.Fatalf("after their time: %v", asked)
	}
	e.shown(t, "fb:post:late1", "m-late1", `{"description":"A burnt shop.","sentiment":"negative","topics":["other"]}`)
	e.shown(t, "fb:post:late2", "m-late2", `{"description":"A road.","sentiment":"neutral","topics":["roads"]}`)
	e.shown(t, "fb:post:same", "m-same", `{"description":"A street.","sentiment":"neutral","topics":["other"]}`)
	e.shown(t, "fb:post:silent", "m-silent", `{"description":"A poster.","sentiment":"neutral"}`)
	for range 3 {
		end()
	}
	if asked["late1"]+asked["late2"] != 3 || asked["same"] != 1 || asked["poster"] != 1 {
		t.Errorf("when they came: %v", asked)
	}
	// The next day the other one's turn comes.
	if _, err := e.s.DB.Exec(ctx, `UPDATE analysis.media_waits SET since = since - interval '1 day' WHERE kind = 'again'`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		end()
	}
	if asked["late1"] != 2 || asked["late2"] != 2 || asked["same"] != 1 || asked["poster"] != 1 {
		t.Errorf("a day later: %v", asked)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.analyses WHERE is_current AND media_seen = 1`); n != 4 {
		t.Errorf("%d posts read with their picture, want 4", n)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.content_index WHERE state = 'analyzed'`); n != 5 {
		t.Errorf("%d posts read, want 5", n)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.analysis_queue`); n != 0 {
		t.Errorf("%d still in the queue", n)
	}
}

// Old posts' files take no money with a share of 0, at any hour, and as much as
// they may with 1; texts keep history's own share.
func TestMediaHistoryShare(t *testing.T) {
	for share, want := range map[float64]bool{0: true, 0.5: false, 1: false} {
		for _, spread := range []bool{false, true} {
			e := setup(t, func(cfg *config.Analysis) {
				cfg.Media.HistoryShare, cfg.Budget.Spread.Enabled = share, spread
				cfg.History.BudgetShare = 0.5
				for name, r := range cfg.Routes {
					r.DailyUSD = 10
					cfg.Routes[name] = r
				}
			})
			clock(e)(12 * time.Hour)
			for _, route := range []string{core.RouteImage, core.RouteVideo} {
				if got, err := e.p.Budget.HistoryWaits(context.Background(), route); err != nil || got != want {
					t.Errorf("share %v, spread %v, %s: old files wait %v (%v), want %v", share, spread, route, got, err, want)
				}
			}
			if got, err := e.p.Budget.HistoryWaits(context.Background(), core.RouteComment); err != nil || got {
				t.Errorf("share %v, spread %v: old comments wait (%v)", share, spread, err)
			}
		}
	}
}
