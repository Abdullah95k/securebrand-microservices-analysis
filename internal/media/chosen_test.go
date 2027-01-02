package media_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// chosenOnly turns media.chosen_comments on, as app does.
func chosenOnly(c *config.Analysis) {
	waitForPosts(c)
	c.Media.ChosenComments.Enabled = true
}

// commentIDs are n comments' IDs, in the sample of one in ten or outside it.
func commentIDs(n int, in bool) []string {
	var out []string
	for i := 0; len(out) < n; i++ {
		if id := fmt.Sprintf("tt:comment:%d", i); core.InSample(id, 0.10) == in {
			out = append(out, id)
		}
	}
	return out
}

// TestPicturesOfChosenCommentsOnly (the owner's D-217): a picture on a comment
// is paid for only when its comment is chosen for reading. It waits for that
// without costing anything; then it is acknowledged as skipped, with a reason
// of its own. When its comment climbs into its post's top ones, the picture is
// read, also after it was skipped while its file is still there. Posts'
// pictures, other platforms' and files read before go on as before.
func TestPicturesOfChosenCommentsOnly(t *testing.T) {
	st, w, fp, objs := setupWith(t, chosenOnly)
	st.CommentShare, st.CommentTop = 0.10, 50
	st.ChosenPictures = w.Cfg.ChosenComments.Platforms
	ctx := context.Background()
	out, in := commentIDs(7, false), commentIDs(1, true)

	now := time.Now().UTC().Truncate(time.Second)
	comment := func(id string) *core.Item {
		return &core.Item{ContentID: id, Platform: "tiktok", Kind: core.KindComment, SourceID: "tt:account:1", ThreadID: "tt:post:1",
			CreatedAt: now.Add(-time.Hour), ObservedAt: now, Text: "تعليق " + id, Status: core.StatusVisible, Version: 1, Counted: true}
	}
	post := &core.Item{ContentID: "tt:post:1", Platform: "tiktok", Kind: core.KindPost, SourceID: "tt:account:1", ThreadID: "tt:post:1",
		CreatedAt: now.Add(-2 * time.Hour), ObservedAt: now, Text: "منشور", Status: core.StatusVisible, Version: 1}
	if _, err := st.Ingest(ctx, []*core.Item{post}, w.P.Plan); err != nil {
		t.Fatal(err)
	}
	owners := map[string]string{"post": "tt:post:1", "new": out[0], "over": out[1], "late": out[2], "gone": out[3], "copy": out[4],
		"other": "fb:comment:1", "sampled": in[0], "margin": out[5]}
	var jobs []*core.MediaJob
	for id, owner := range owners {
		j := contractJob(id, "attachment", "", 72*time.Hour)
		j.OwnerContentID = owner
		switch id {
		case "post", "copy":
			j.Sha256 = "the-same-file"
		case "other":
			j.Platform, j.Role = "facebook", "content"
		case "margin":
			j.DeleteAfter = time.Now().Add(11 * time.Hour) // inside owner_margin
		}
		objs["b/"+id] = pngBytes(t, 100+len(jobs), 100)
		jobs = append(jobs, j)
	}
	if _, err := st.InsertMediaJobs(ctx, jobs, "analysis"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET received_at = now() - interval '25 hours'
		WHERE media_id = ANY('{over,late,gone,sampled}')`); err != nil {
		t.Fatal(err)
	}
	// The copy's original first.
	if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET not_before = now() + interval '1 hour' WHERE media_id <> 'post'`); err != nil {
		t.Fatal(err)
	}
	all := func() {
		t.Helper()
		for n := 1; n > 0; {
			var err error
			if n, err = w.Once(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	all()
	if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET not_before = now() WHERE state = 'pending'`); err != nil {
		t.Fatal(err)
	}
	all()
	state := func(id string) string {
		t.Helper()
		var s, reason string
		if err := st.DB.QueryRow(ctx, `SELECT state, coalesce(last_error, '') FROM analysis.media_jobs WHERE media_id = $1`, id).Scan(&s, &reason); err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(s + " " + reason)
	}
	const notChosen = "skipped " + store.CommentNotChosen
	check := func(when string, want map[string]string) {
		t.Helper()
		for id, s := range want {
			if got := state(id); got != s {
				t.Errorf("%s: %s is %q, want %q", when, id, got, s)
			}
		}
	}
	check("before any is chosen", map[string]string{"post": "done", "other": "done", "copy": "done", "new": "pending", "sampled": "pending",
		"over": notChosen, "late": notChosen, "gone": notChosen, "margin": notChosen})
	if fp.Calls() != 2 {
		t.Fatalf("%d paid calls, want 2 (the post's picture and the other platform's)", fp.Calls())
	}
	if _, tries, wait := due(t, st, "new"); tries != 0 || wait < 5*time.Hour || wait > 6*time.Hour {
		t.Errorf("the new one: %d tries, due in %v; want no try, the next look in six hours", tries, wait)
	}
	if acks := contractAcks(t, st); len(acks["over"]) != 1 || acks["over"][0].Reason != store.CommentNotChosen || len(acks["new"]) != 0 {
		t.Errorf("acknowledgements: over %v, new %v; want over's reason, none of new", acks["over"], acks["new"])
	}

	// They arrive, and are held unread: the waiting picture goes on waiting.
	var held []*core.Item
	for _, id := range out[:4] {
		held = append(held, comment(id))
	}
	if run, err := st.Ingest(ctx, held, w.P.Plan); err != nil || run.NotSampled != 4 {
		t.Fatalf("held: %+v, %v", run, err)
	}
	if _, err := st.WakeMediaOf(ctx, out[:4]); err != nil {
		t.Fatal(err)
	}
	all()
	check("held unread", map[string]string{"new": "pending", "over": notChosen})

	// Three of them climb into the top; the file of one is deleted by then.
	delete(objs, "b/gone")
	var counts []core.CommentCounts
	for _, id := range []string{out[0], out[2], out[3]} {
		counts = append(counts, core.CommentCounts{ContentID: id, PostID: "tt:post:1", Platform: "tiktok", Score: 100, ObservedAt: now.Add(time.Minute)})
	}
	if _, err := st.UpsertCommentCounts(ctx, counts); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RankComments(ctx, 50, 1, 10, w.P.Plan); err != nil {
		t.Fatal(err)
	}
	var asked []string
	fp.Fail = func(req provider.Request) error { asked = append(asked, req.User); return nil }
	all()
	check("three chosen", map[string]string{"new": "done", "late": "done", "gone": notChosen, "over": notChosen})
	if len(asked) != 2 || !strings.Contains(strings.Join(asked, "\n"), "تعليق "+out[0]) {
		t.Errorf("%d paid calls, want 2 with their comments' text", len(asked))
	}
	if acks := contractAcks(t, st); len(acks["late"]) != 2 || acks["late"][1].Reason != "" {
		t.Errorf("the late one's acknowledgements: %v, want skipped, then processed", acks["late"])
	}
}

// TestPicturesOfCommentsNotChosenOff: with the setting off, as it is by
// default, a comment's picture is read whether its comment is or not.
func TestPicturesOfCommentsNotChosenOff(t *testing.T) {
	st, w, fp, objs := setupWith(t, waitForPosts)
	st.CommentShare = 0.10
	ctx := context.Background()
	j := contractJob("p", "attachment", "", 72*time.Hour)
	j.OwnerContentID = commentIDs(1, false)[0]
	objs["b/p"] = pngBytes(t, 100, 100)
	if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{j}, "analysis"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if s, _, _ := due(t, st, "p"); s != "done" || fp.Calls() != 1 {
		t.Fatalf("%s with %d calls, want read", s, fp.Calls())
	}
}

// TestPicturesOfLightComments: a picture waits for a comment that its ID puts
// in the sample, but not for one of a light reading (the owner's D-232), which
// the sample never takes: with chosen_comments it waits no longer than for any
// comment outside it.
func TestPicturesOfLightComments(t *testing.T) {
	for _, chosen := range []bool{false, true} {
		t.Run(fmt.Sprint("chosen ", chosen), func(t *testing.T) {
			st, w, _, objs := setupWith(t, map[bool]func(*config.Analysis){false: waitForPosts, true: chosenOnly}[chosen])
			st.CommentShare, st.CommentTop, st.ShortHolds = 0.10, 50, true
			ctx := context.Background()
			now := time.Now().UTC().Truncate(time.Second)
			ids := commentIDs(2, true)
			var jobs []*core.MediaJob
			for i, id := range []string{"light", "full"} {
				j := contractJob(id, "attachment", "", 72*time.Hour)
				j.OwnerContentID = ids[i]
				objs["b/"+id] = pngBytes(t, 100+i, 100)
				jobs = append(jobs, j)
				it := &core.Item{ContentID: ids[i], Platform: "tiktok", Kind: core.KindComment, SourceID: "tt:account:1", ThreadID: "tt:post:1",
					CreatedAt: now.Add(-time.Hour), ObservedAt: now, Text: "تعليق", Status: core.StatusVisible, Version: 1, Counted: true}
				if id == "light" {
					it.Selection = "top"
				}
				// No room in the queue: the sample's one is held too.
				if _, err := st.Ingest(ctx, []*core.Item{it}, func(it *core.Item) store.Plan {
					p := w.P.Plan(it)
					p.NoRoom = true
					return p
				}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := st.InsertMediaJobs(ctx, jobs, "analysis"); err != nil {
				t.Fatal(err)
			}
			if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET received_at = now() - interval '25 hours'`); err != nil {
				t.Fatal(err)
			}
			for n := 1; n > 0; {
				var err error
				if n, err = w.Once(ctx); err != nil {
					t.Fatal(err)
				}
			}
			want := map[string]string{"light": "done", "full": "pending"}
			if chosen {
				want["light"] = "skipped"
			}
			for id, s := range want {
				if got, _, _ := due(t, st, id); got != s {
					t.Errorf("the %s one's picture is %s, want %s", id, got, s)
				}
			}
		})
	}
}

// TestFacesOfCommentsNotChosen: such a picture's faces are looked for before
// it is skipped; while the face server is down it comes back for them.
func TestFacesOfCommentsNotChosen(t *testing.T) {
	st, w, f, _, objs, calls := facesSetup(t, 1, func(c *config.Analysis) {
		c.Media.ChosenComments.Enabled, c.Media.ChosenComments.Wait = true, 0
	})
	st.CommentShare = 0.10
	ctx := context.Background()
	j := contractJob("p", "attachment", "", 72*time.Hour)
	j.OwnerContentID = commentIDs(1, false)[0]
	objs["b/p"] = pngBytes(t, 200, 200)
	if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{j}, "analysis"); err != nil {
		t.Fatal(err)
	}
	f.err = fmt.Errorf("connection refused")
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if s, tries, later := jobState(t, st, "p"); s != "pending" || tries != 0 || !later {
		t.Fatalf("with the face server down: %s, %d tries, later %v", s, tries, later)
	}
	f.err = nil
	if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET not_before = now()`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	var linked int
	if err := st.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.face_media WHERE media_id = 'p'`).Scan(&linked); err != nil {
		t.Fatal(err)
	}
	if s, _, _ := jobState(t, st, "p"); s != "skipped" || linked != 1 || calls() != 0 {
		t.Fatalf("%s, %d face links, %d paid calls; want skipped with its faces and none paid", s, linked, calls())
	}
}
