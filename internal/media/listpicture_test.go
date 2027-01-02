package media_test

import (
	"context"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

func listPicturesOn(c *config.Analysis) { c.Media.ListPictures = true }

// igPicture is a picture of an Instagram post, role content.
func igPicture(post, id string, file []byte) *core.MediaJob {
	j := contractJob(id, "content", "", 72*time.Hour)
	j.OwnerContentID, j.Platform, j.SourceID = post, "instagram", "ig:account:1"
	if file != nil {
		j.Sha256 = sum(file)
	}
	return j
}

func readFrom(t *testing.T, st *store.Store, id string) (from string) {
	t.Helper()
	if err := st.DB.QueryRow(context.Background(), `SELECT coalesce(reused_from, '') FROM analysis.media_analyses WHERE media_id = $1`, id).Scan(&from); err != nil {
		t.Fatalf("%s: %v", id, err)
	}
	return from
}

// TestListPicture: an Instagram post's small picture, from its account's list,
// and the large one of its page are paid for once, whichever comes first, and
// faces are looked for in the large one alone. The first picture in a carousel
// is the same file as its large one, so it is paid for with them, and the others
// for themselves. Off, each is read and has its faces looked for.
func TestListPicture(t *testing.T) {
	ctx := context.Background()
	const post = "ig:post:3535000000000000001"
	list, page := core.ListPicture(post)
	small, large, other := pngBytes(t, 64, 64), pngBytes(t, 120, 120), pngBytes(t, 130, 130)
	type step struct {
		id            string
		file          []byte
		stored        bool // the file is there to be fetched
		vision, faces int  // asked for so far
		from          string
	}
	for name, c := range map[string]struct {
		off   bool
		steps []step
	}{
		"the list's first": {steps: []step{
			{list, small, true, 1, 0, ""},
			{page, large, true, 1, 1, list},
			{"ig:media:first", large, false, 1, 1, page}, // the same file: its faces are known
			{"ig:media:second", other, true, 2, 2, ""},
		}},
		"the page's first": {steps: []step{
			{page, large, true, 1, 1, ""},
			{list, small, false, 1, 1, page}, // not even fetched
		}},
		"off": {off: true, steps: []step{
			{list, small, true, 1, 1, ""},
			{page, large, true, 2, 2, ""},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			st, w, f, _, objs, calls := facesSetup(t, 1, func(cfg *config.Analysis) { cfg.Media.ListPictures = !c.off })
			for _, s := range c.steps {
				if s.stored {
					objs["b/"+s.id] = s.file
				}
				if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{igPicture(post, s.id, s.file)}, "analysis"); err != nil {
					t.Fatal(err)
				}
				if _, err := w.Once(ctx); err != nil {
					t.Fatal(err)
				}
				if state, tries, _ := jobState(t, st, s.id); state != "done" {
					t.Fatalf("%s: %s, %d tries, want done", s.id, state, tries)
				}
				if calls() != s.vision || f.count() != s.faces || readFrom(t, st, s.id) != s.from {
					t.Fatalf("%s: read %d times so far, faces %d, from %q; want %d, %d, %q", s.id, calls(), f.count(), readFrom(t, st, s.id),
						s.vision, s.faces, s.from)
				}
			}
			// Every one has a result of its own.
			var n int
			if err := st.DB.QueryRow(ctx, `SELECT count(DISTINCT key) FROM analysis.outbox WHERE topic = 'analysis.media.v1'`).Scan(&n); err != nil || n != len(c.steps) {
				t.Fatalf("%d results sent, want %d (%v)", n, len(c.steps), err)
			}
		})
	}
	// The first picture of the carousel is taken before the large one it is.
	t.Run("first of a carousel before the large one", func(t *testing.T) {
		st, w, _, _, objs, calls := facesSetup(t, 1, listPicturesOn)
		once := func(ids ...string) {
			t.Helper()
			for _, id := range ids {
				file := large
				if id == list {
					file = small
				}
				objs["b/"+id] = file
				if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{igPicture(post, id, file)}, "analysis"); err != nil {
					t.Fatal(err)
				}
			}
		}
		once(list)
		if _, err := w.Once(ctx); err != nil {
			t.Fatal(err)
		}
		once(page, "ig:media:first")
		if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET not_before = now() + interval '1 hour' WHERE media_id = $1`, page); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Once(ctx); err != nil {
			t.Fatal(err)
		}
		if calls() != 1 || readFrom(t, st, "ig:media:first") != list {
			t.Fatalf("read %d times, the first picture from %q; want once, from the list's", calls(), readFrom(t, st, "ig:media:first"))
		}
	})
}

// TestListPictureAtOnce: the large picture waits while the small one is read, or
// is in a batch, and another post's picture doesn't.
func TestListPictureAtOnce(t *testing.T) {
	ctx := context.Background()
	list, page := core.ListPicture("ig:post:1")
	announce := func(t *testing.T, e batchEnv, owner string, ids ...string) {
		t.Helper()
		for _, id := range ids {
			file := pngBytes(t, 100+len(e.objs.objects), 90) // each another file
			e.objs.objects["b/"+id] = file
			if _, err := e.st.InsertMediaJobs(ctx, []*core.MediaJob{igPicture(owner, id, file)}, "analysis"); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Run("real time", func(t *testing.T) {
		e := newBatchEnv(t, listPicturesOn)
		announce(t, e, "ig:post:1", list, page)
		e.together(t, false)
		if n := e.count(t, `SELECT count(*) FROM analysis.media_jobs WHERE state = 'pending' AND tries = 0 AND not_before > now()`); n != 1 || e.fp.Calls() != 1 {
			t.Fatalf("%d waiting, %d answered; want 1 and 1", n, e.fp.Calls())
		}
		e.wake(t)
		e.work(t, 1)
		if n := e.count(t, `SELECT count(*) FROM analysis.media_analyses WHERE reused_from IN ($1, $2)`, list, page); n != 1 || e.fp.Calls() != 1 {
			t.Fatalf("%d reused, %d answered; want 1 and 1", n, e.fp.Calls())
		}
	})
	t.Run("batch", func(t *testing.T) {
		e := newBatchEnv(t, listPicturesOn)
		at := time.Now().UTC().Add(-40 * 24 * time.Hour).Truncate(time.Second)
		for _, id := range []string{"ig:post:1", "ig:post:2"} {
			if _, err := e.st.Ingest(ctx, []*core.Item{{ContentID: id, Platform: "instagram", Kind: core.KindPost, SourceID: "ig:account:1", ThreadID: id,
				CreatedAt: at, ObservedAt: at, Text: "نص", Status: core.StatusVisible, Version: 1}}, e.w.P.Plan); err != nil {
				t.Fatal(err)
			}
		}
		_, others := core.ListPicture("ig:post:2")
		announce(t, e, "ig:post:1", list)
		e.work(t, 1)
		announce(t, e, "ig:post:1", page)
		e.work(t, 1)
		announce(t, e, "ig:post:2", others)
		e.work(t, 1)
		if state, tries, in := due(t, e.st, page); state != "pending" || tries != 0 || in < 29*time.Minute {
			t.Fatalf("the page's: %s, %d tries, due in %v; want it to wait for the batch", state, tries, in)
		}
		e.w.SendBatch(ctx, 0)
		if pictures, _ := e.batched(t); pictures != 2 {
			t.Fatalf("%d pictures in the batch, want the list's and the other post's", pictures)
		}
		e.poll(t)
		e.wake(t)
		e.work(t, 1)
		if got := readFrom(t, e.st, page); got != list || e.fp.Calls() != 2 {
			t.Fatalf("the page's read from %q, %d answered; want the list's, 2", got, e.fp.Calls())
		}
	})
}
