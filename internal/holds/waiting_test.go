package holds

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

const (
	waits   = `SELECT content_id FROM analysis.analysis_queue ORDER BY 1`
	stored  = `SELECT content_id FROM analysis.content_items ORDER BY 1`
	unread  = `SELECT content_id FROM analysis.comment_holds WHERE read_at IS NULL AND status = 'visible' ORDER BY 1`
	oldPass = `SELECT concat_ws('/', comments, pages, named, busy, there, other, missing, moved, (ended_at IS NOT NULL)::text)
		FROM analysis.old_comment_passes ORDER BY started_at`
)

// oldBench is a bench with old comments on the list: 0 and 1 of the sample, 2
// and 3 among their post's top ones; 4 is on a page a client has, 5 names
// one, and 6 is new.
func oldBench(t *testing.T) *bench {
	b := newBench(t)
	b.now = time.Date(b.at.Year(), b.at.Month(), b.at.Day()+1, 9, 0, 0, 0, b.s.Loc)
	b.job.Kept = func(context.Context) (Kept, error) {
		return func(it *core.Item) (page, named bool) {
			return it.SourceID == "fb:page:client", strings.Contains(it.Text, "زبون")
		}, nil
	}
	b.s.CommentShare, b.s.CommentTop = 1, 2
	for i := range 7 {
		it := b.old(i)
		switch i {
		case 2, 3:
			b.s.CommentShare, it.Score = 0.0000001, 5 // held first, then ranked
		case 4:
			it.SourceID = "fb:page:client"
		case 5:
			it.Text = "تعليق عن زبون"
		case 6:
			it.CreatedAt = b.at
		}
		b.put(it)
		b.s.CommentShare = 1
	}
	b.rank()
	b.want("on the list", b.ids(waits), "[fb:comment:0 fb:comment:1 fb:comment:2 fb:comment:3 fb:comment:4 fb:comment:5 fb:comment:6]")
	return b
}

// old is a comment published two months ago, under a post of its own; ClickHouse
// has it.
func (b *bench) old(i int) *core.Item {
	it := b.item(fmt.Sprintf("fb:comment:%d", i), fmt.Sprintf("تعليق قديم %d", i))
	it.CreatedAt = b.at.AddDate(0, -2, 0)
	it.ThreadID, it.ParentID = fmt.Sprintf("fb:post:%d", i), fmt.Sprintf("fb:post:%d", i)
	return it
}

func (b *bench) byAge(it *core.Item) store.Plan {
	p := b.plan(it)
	if b.at.Sub(it.CreatedAt) > 72*time.Hour {
		p.Priority = core.PriorityHistory
	}
	return p
}

func (b *bench) put(it *core.Item) {
	b.Helper()
	if _, err := b.s.Ingest(context.Background(), []*core.Item{it}, b.byAge); err != nil {
		b.Fatal(err)
	}
	b.ch.texts[it.ContentID] = archive.NewStoredTexts(it.Version, it.Text)
	b.ch.items[it.ContentID] = it
}

func (b *bench) rank() store.RankRun {
	b.Helper()
	run, err := b.s.RankComments(context.Background(), 2, 1, 100, b.byAge)
	if err != nil {
		b.Fatal(err)
	}
	return run
}

// TestWaitingCheckOnly: without set_aside the old comments are only counted,
// once a week, and nothing else changes.
func TestWaitingCheckOnly(t *testing.T) {
	b := oldBench(t)
	delete(b.ch.texts, "fb:comment:1")
	b.ch.texts["fb:comment:3"] = archive.NewStoredTexts(1, "نص آخر")
	all := func() string { return b.ids(waits) + b.ids(stored) + b.ids(unread) + b.ids(heldIDs) }
	before := all()
	b.run(b.job.Waiting)
	b.want("counted", b.ids(oldPass), "[6/1/1/0/2/1/1/0/true]")
	b.want("nothing changed", all(), before)
	b.now = b.now.Add(6 * 24 * time.Hour)
	b.run(b.job.Waiting)
	b.want("within the week", b.ids(oldPass), "[6/1/1/0/2/1/1/0/true]")
	b.now = b.now.Add(24 * time.Hour)
	b.run(b.job.Waiting)
	b.want("a week later", b.ids(oldPass), "[6/1/1/0/2/1/1/0/true 6/1/1/0/2/1/1/0/true]")
}

// TestWaitingSetAside: old comments that ClickHouse has are held unread again;
// what it lacks, what is on a client's page or names it, and every new one stays.
func TestWaitingSetAside(t *testing.T) {
	defer func(n int) { batch = n }(batch)
	batch = 2
	b := oldBench(t)
	b.job.SetAside = true
	delete(b.ch.texts, "fb:comment:1")
	b.run(b.job.Waiting)
	b.want("counted", b.ids(oldPass), "[6/1/1/0/3/0/1/3/true]")
	b.want("the list", b.ids(waits), "[fb:comment:1 fb:comment:4 fb:comment:5 fb:comment:6]")
	b.want("stored", b.ids(stored), "[fb:comment:1 fb:comment:4 fb:comment:5 fb:comment:6]")
	b.want("held unread", b.ids(unread), "[fb:comment:0 fb:comment:2 fb:comment:3]")
	b.want("each once", b.ids(`SELECT count(*) FROM analysis.comment_holds`), "[3]")
	b.want("those of the sample left out", b.ids(`SELECT content_id FROM analysis.comment_holds WHERE left_out AND read_at IS NULL ORDER BY 1`),
		"[fb:comment:0]") // 2 and 3 were held outside it
	b.want("the top ones' posts wait", b.ids(`SELECT post_id FROM analysis.comment_rank_later ORDER BY 1`), "[fb:post:2 fb:post:3]")
	b.want("none to be ranked", b.ids(`SELECT post_id FROM analysis.comment_rank_todo ORDER BY 1`), "[]")

	// What came to ClickHouse since goes with the next day's pass.
	b.ch.texts["fb:comment:1"] = archive.NewStoredTexts(b.at.UnixMicro(), "تعليق قديم 1")
	b.now = b.now.Add(24 * time.Hour)
	b.run(b.job.Waiting)
	b.want("the next day", b.ids(waits), "[fb:comment:4 fb:comment:5 fb:comment:6]")
}

// TestWaitingWayBackSample: a comment of the sample set aside is read after all
// through read_back, also once its piece has gone.
func TestWaitingWayBackSample(t *testing.T) {
	for _, gone := range []bool{false, true} {
		t.Run(fmt.Sprint(gone), func(t *testing.T) {
			b := oldBench(t)
			b.job.SetAside = true
			b.run(b.job.Waiting)
			if gone {
				b.dropAll()
			}
			b.job.SetAside = false
			b.job.BackSince, b.job.BackBelow = b.at.Truncate(24*time.Hour).AddDate(0, -3, 0), 100
			b.run(b.job.Back)
			b.want("read again", b.ids(`SELECT concat_ws(' ', content_id, read_reason) FROM analysis.content_items WHERE content_id < 'fb:comment:4' ORDER BY 1`),
				"[fb:comment:0 sample fb:comment:1 sample fb:comment:2 sample fb:comment:3 sample]")
			b.want("the list", b.ids(waits), "[fb:comment:0 fb:comment:1 fb:comment:2 fb:comment:3 fb:comment:4 fb:comment:5 fb:comment:6]")
			b.want("none held unread", b.ids(unread), "[]")
		})
	}
}

// TestWaitingWayBackTop: an old post's top comment set aside waits while old
// ones do, however often its post is ranked, and is read once they don't.
func TestWaitingWayBackTop(t *testing.T) {
	for _, gone := range []bool{false, true} {
		t.Run(fmt.Sprint(gone), func(t *testing.T) {
			b := oldBench(t)
			b.job.SetAside = true
			wait := true
			b.s.OldTopsWait = func(context.Context) bool { return wait }
			b.run(b.job.Waiting)
			if gone {
				b.dropAll()
			}
			b.exec(`INSERT INTO analysis.comment_rank_todo (post_id) VALUES ('fb:post:2')`)
			if run := b.rank(); run.Posts != 1 || run.Waits["facebook"] != 1 || run.Fetch != 0 || len(run.Read["facebook"]) != 0 {
				t.Fatalf("ranked while old ones wait: %+v", run)
			}
			b.want("still waiting", b.ids(`SELECT post_id FROM analysis.comment_rank_later ORDER BY 1`), "[fb:post:2 fb:post:3]")
			b.want("nothing to fetch", b.ids(`SELECT content_id FROM analysis.comment_fetches`), "[]")
			b.want("the list", b.ids(waits), "[fb:comment:4 fb:comment:5 fb:comment:6]")

			wait = false
			b.run(func(ctx context.Context) error { _, err := b.s.RankLater(ctx, 100); return err })
			b.rank()
			if gone {
				b.job.Plan = b.byAge
				b.run(b.job.Fetch)
			}
			b.want("read as top ones", b.ids(`SELECT concat_ws(' ', content_id, read_reason) FROM analysis.content_items WHERE content_id < 'fb:comment:4' ORDER BY 1`),
				"[fb:comment:2 top fb:comment:3 top]")
			b.want("the list after", b.ids(waits), "[fb:comment:2 fb:comment:3 fb:comment:4 fb:comment:5 fb:comment:6]")
		})
	}
}

// dropAll lets the pieces of today go, ClickHouse having them.
func (b *bench) dropAll() {
	b.Helper()
	now := b.now
	b.s.HoldsGo, b.job.Drop = true, true
	if _, err := b.s.HoldPieces(context.Background(), b.now); err != nil {
		b.Fatal(err)
	}
	b.now = b.now.Add(24 * time.Hour)
	if _, err := b.s.HoldPieces(context.Background(), b.now); err != nil {
		b.Fatal(err)
	}
	b.run(b.job.Check)
	b.want("the pieces have gone", b.ids(unread), "[]")
	b.now = now
}

// TestWaitingRests: nothing runs in the hours of rest, and a pass that they
// stop goes on after them where it was.
func TestWaitingRests(t *testing.T) {
	b := oldBench(t)
	b.job.SetAside = true
	b.job.RestFrom, b.job.RestUntil = 3*time.Hour+15*time.Minute, 6*time.Hour+30*time.Minute
	day := time.Date(b.now.Year(), b.now.Month(), b.now.Day(), 0, 0, 0, 0, b.s.Loc)
	for _, at := range []string{"3h15m", "5h", "6h29m59s"} {
		d, _ := time.ParseDuration(at)
		b.now = day.Add(d)
		b.run(b.job.Waiting)
		b.want(at, b.ids(oldPass), "[]")
	}
	// The hours begin between the lookup and the first step.
	b.now = day.Add(3*time.Hour + 14*time.Minute)
	kept := b.job.Kept
	b.job.Kept = func(ctx context.Context) (Kept, error) {
		f, err := kept(ctx)
		return func(it *core.Item) (bool, bool) { b.now = day.Add(4 * time.Hour); return f(it) }, err
	}
	b.run(b.job.Waiting)
	b.want("stopped", b.ids(oldPass), "[0/0/0/0/0/0/0/0/false]")
	b.want("nothing held", b.ids(unread), "[]")
	b.job.Kept = kept
	b.now = day.Add(6*time.Hour + 30*time.Minute)
	b.run(b.job.Waiting)
	b.want("after them", b.ids(oldPass), "[6/1/1/0/4/0/0/4/true]")
}

// TestWaitingNeedsLists: without the portal's names nothing is looked at.
func TestWaitingNeedsLists(t *testing.T) {
	b := oldBench(t)
	b.job.SetAside = true
	b.job.Kept = func(context.Context) (Kept, error) { return nil, nil }
	before := b.ids(waits)
	b.run(b.job.Waiting)
	b.want("the list", b.ids(waits), before)
	b.want("the pass", b.ids(oldPass), "[0/0/0/0/0/0/0/0/false]")
}

// TestWaitingSharesRows: with the hour's rows used up the pass waits, and looks
// at the same ones again.
func TestWaitingSharesRows(t *testing.T) {
	defer func(n int) { batch = n }(batch)
	batch = 2
	b := oldBench(t)
	b.job.SetAside = true
	b.now = b.now.Truncate(time.Hour)
	b.job.Rows = 3 // a lookup takes two
	var got []string
	for range 4 {
		b.run(b.job.Waiting)
		got = append(got, b.ids(`SELECT moved FROM analysis.old_comment_passes`))
		b.now = b.now.Add(time.Hour)
	}
	if want := []string{"[2]", "[4]", "[4]", "[4]"}; !slices.Equal(got, want) {
		t.Fatalf("moved by the hour: %v, want %v", got, want)
	}
	b.want("in the end", b.ids(oldPass), "[6/1/1/0/4/0/0/4/true]")
}
