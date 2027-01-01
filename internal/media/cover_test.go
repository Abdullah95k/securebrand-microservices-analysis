package media_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
)

// coverEnv is a worker that reads covers with their videos, and the requests
// its provider got.
type coverEnv struct {
	batchEnv
	clip []byte
	mu   *sync.Mutex
	reqs *[]provider.Request
}

func newCoverEnv(t *testing.T, edit func(*config.Analysis)) coverEnv {
	t.Helper()
	clip, err := os.ReadFile(testVideo(t))
	if err != nil {
		t.Fatal(err)
	}
	e := coverEnv{clip: clip, mu: &sync.Mutex{}, reqs: &[]provider.Request{}, batchEnv: newBatchEnv(t, func(c *config.Analysis) {
		c.Media.Video.WithCover, c.Media.Batch.Videos = true, true
		if edit != nil {
			edit(c)
		}
	})}
	e.fp.Speech = "كلام"
	e.fp.Fail = func(req provider.Request) error {
		e.mu.Lock()
		defer e.mu.Unlock()
		*e.reqs = append(*e.reqs, req)
		return nil
	}
	return e
}

// add announces a file of the post named by its ID's first part ("new.cover",
// "old.video"): its second part is the role, but for a video.
func (e coverEnv) add(t *testing.T, ids ...string) {
	t.Helper()
	for _, id := range ids {
		post, role, _ := strings.Cut(id, ".")
		j := contractJob(id, role, "", 72*time.Hour)
		j.OwnerContentID = "tt:post:" + post
		e.objs.objects["b/"+id] = pngBytes(t, 100+len(e.objs.objects), 100)
		if role == "video" {
			j.Kind, j.Role, j.DurationMS = "video", "content", 6000
			e.objs.objects["b/"+id] = e.clip
		}
		if _, err := e.st.InsertMediaJobs(context.Background(), []*core.MediaJob{j}, "analysis"); err != nil {
			t.Fatal(err)
		}
	}
}

func (e coverEnv) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := e.st.DB.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

// pictures is how many pictures each request had, and whether the last was
// said to be a cover.
func (e coverEnv) pictures() (n []int, covers []bool) {
	for _, r := range *e.reqs {
		n, covers = append(n, len(r.Images)), append(covers, strings.Contains(r.User, prompt.CoverToo))
	}
	return n, covers
}

func (e coverEnv) why(t *testing.T, id string) (state, reason string) {
	t.Helper()
	if err := e.st.DB.QueryRow(context.Background(), `SELECT state, coalesce(last_error, '') FROM analysis.media_jobs WHERE media_id = $1`, id).Scan(&state, &reason); err != nil {
		t.Fatal(err)
	}
	return state, reason
}

// TestCoverReadWithVideo: a cover waits for its post's video, also one not
// announced yet, and goes into its request as one more picture. It is
// acknowledged with the video's result, and has none of its own.
func TestCoverReadWithVideo(t *testing.T) {
	e := newCoverEnv(t, nil)
	e.add(t, "new.cover")
	e.work(t, 2)
	e.state(t, "new.cover", "pending")
	if n := e.count(t, `SELECT (extract(epoch FROM not_before - received_at) / 60)::int FROM analysis.media_jobs`); n != 60 || e.fp.Calls() != 0 {
		t.Fatalf("looks again %d minutes after it came, want 60; %d requests", n, e.fp.Calls())
	}
	e.add(t, "new.video")
	e.work(t, 2)
	e.state(t, "new.video", "done")
	if state, why := e.why(t, "new.cover"); state != "skipped" || why != "read_with_video" {
		t.Fatalf("the cover is %s, %q", state, why)
	}
	if n, covers := e.pictures(); len(n) != 1 || n[0] != 4 || !covers[0] {
		t.Fatalf("requests with %v pictures, cover %v; want one of 3 frames and the cover", n, covers)
	}
	a := contractAcks(t, e.st)
	if len(a["new.video"]) != 1 || len(a["new.cover"]) != 1 || a["new.cover"][0].GetReason() != "read_with_video" {
		t.Fatalf("acknowledged: %v", a)
	}
	var version, said string
	if err := e.st.DB.QueryRow(context.Background(), `SELECT prompt_version, transcript FROM analysis.media_analyses WHERE media_id = 'new.video'`).Scan(&version, &said); err != nil {
		t.Fatal(err)
	}
	if version != e.w.P.MediaParts().PromptVersion()+"+cover" || said != "كلام" {
		t.Fatalf("stored under %q with %q", version, said)
	}
	if s := prompt.SchemaOf(version); s != e.w.P.MediaParts().SchemaVersion() {
		t.Fatalf("schema %q", s)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.media_analyses`); n != 1 {
		t.Fatalf("%d results, want the video's", n)
	}

	// A cover that comes after its video was read goes alone.
	e.add(t, "new.cover2")
	e.exec(t, `UPDATE analysis.media_jobs SET role = 'cover' WHERE media_id = 'new.cover2'`)
	e.work(t, 1)
	e.state(t, "new.cover2", "done")
}

// TestCoverReadAlone: a cover isn't kept waiting for a video that isn't read,
// in its last hours, or beside photos; and as ever with the setting off.
func TestCoverReadAlone(t *testing.T) {
	for name, c := range map[string]struct {
		files []string
		edit  string
		off   bool
	}{
		"video given up":        {[]string{"new.cover", "new.video"}, `UPDATE analysis.media_jobs SET state = 'failed' WHERE kind = 'video'`, false},
		"photos":                {[]string{"new.cover", "new.content"}, `UPDATE analysis.media_jobs SET state = 'done' WHERE role = 'content'`, false},
		"no video after 1 hour": {[]string{"new.cover"}, `UPDATE analysis.media_jobs SET received_at = now() - interval '61 minutes'`, false},
		"its last hours": {[]string{"new.cover", "new.video"}, `UPDATE analysis.media_jobs SET delete_after = now() + interval '5 hours',
			not_before = CASE WHEN kind = 'video' THEN now() + interval '1 hour' ELSE not_before END`, false},
		"a day": {[]string{"new.cover", "new.video"}, `UPDATE analysis.media_jobs SET received_at = now() - interval '25 hours',
			not_before = CASE WHEN kind = 'video' THEN now() + interval '1 hour' ELSE not_before END`, false},
		"off": {[]string{"new.cover"}, `SELECT 1`, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newCoverEnv(t, func(a *config.Analysis) { a.Media.Video.WithCover = !c.off })
			e.add(t, c.files...)
			e.exec(t, c.edit)
			e.work(t, 1)
			e.state(t, "new.cover", "done")
			if n, covers := e.pictures(); len(n) != 1 || n[0] != 1 || covers[0] {
				t.Fatalf("requests with %v pictures, %v", n, covers)
			}
		})
	}
}

// TestCoverThatCantBeRead: its video is read without it, and it goes its own
// way.
func TestCoverThatCantBeRead(t *testing.T) {
	e := newCoverEnv(t, nil)
	e.add(t, "new.cover", "new.video")
	e.objs.objects["b/new.cover"] = []byte("no picture")
	e.work(t, 3)
	e.state(t, "new.video", "done")
	e.state(t, "new.cover", "failed")
	if n, covers := e.pictures(); len(n) != 1 || n[0] != 3 || covers[0] {
		t.Fatalf("requests with %v pictures, %v", n, covers)
	}
}

// TestVideosInBatches: an old post's video goes into the same batch as the
// pictures, with its cover, its frames taken and its speech heard before. Its
// result has both, at half the price.
func TestVideosInBatches(t *testing.T) {
	e := newCoverEnv(t, nil)
	ctx := context.Background()
	e.add(t, "old.cover", "old.video", "old.content", "new.video")
	e.work(t, 6)
	e.state(t, "new.video", "done")
	e.state(t, "old.video", "pending")
	e.state(t, "old.cover", "pending")
	if p, _ := e.batched(t); p != 3 {
		t.Fatalf("%d files in a batch, want the old post's three", p)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.provider_requests WHERE lane = 'batch'`); n != 2 {
		t.Fatalf("%d requests, want one for the picture and one for the video with its cover", n)
	}
	// Under way, each counts on its own route.
	if n := e.count(t, `SELECT count(DISTINCT route) FROM analysis.provider_requests WHERE lane = 'batch'`); n != 2 {
		t.Fatalf("requests on %d routes", n)
	}
	e.w.SendBatch(ctx, 0)
	if p, b := e.batched(t); p != 3 || b != 1 {
		t.Fatalf("%d files in %d batches", p, b)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.media_jobs WHERE batch_request IS NOT NULL AND lease_until < now() + interval '1 hour'`); n != 0 {
		t.Fatalf("%d files aren't leased for the batch's time", n)
	}
	e.poll(t)
	e.state(t, "old.video", "done")
	e.state(t, "old.content", "done")
	if state, why := e.why(t, "old.cover"); state != "skipped" || why != "read_with_video" {
		t.Fatalf("the cover is %s, %q", state, why)
	}
	var said, source, version string
	if err := e.st.DB.QueryRow(ctx, `SELECT transcript, result->>'transcript_source', prompt_version FROM analysis.media_analyses WHERE media_id = 'old.video'`).Scan(&said, &source, &version); err != nil {
		t.Fatal(err)
	}
	if said != "كلام" || source == "" || !strings.HasSuffix(version, "+cover") {
		t.Fatalf("stored %q from %q under %q", said, source, version)
	}
	if a := contractAcks(t, e.st); len(a["old.video"]) != 1 || len(a["old.cover"]) != 1 {
		t.Fatalf("acknowledged: %v", a)
	}
	// Off, a video goes in real time, also an old one.
	e.w.Cfg.Batch.Videos = false
	e.add(t, "old.video")
	e.exec(t, `UPDATE analysis.media_jobs SET state = 'pending', not_before = now() WHERE media_id = 'old.video'`)
	e.work(t, 1)
	e.state(t, "old.video", "done")
}

// TestVideoBatchWithoutAnswer: with no usable answer the video goes alone in
// real time, and takes its cover again; refused, the cover is read alone; a
// batch that isn't sent gives both back.
func TestVideoBatchWithoutAnswer(t *testing.T) {
	ctx := context.Background()
	t.Run("no answer", func(t *testing.T) {
		e := newCoverEnv(t, nil)
		e.add(t, "old.cover", "old.video")
		e.work(t, 2)
		e.w.SendBatch(ctx, 0)
		e.fp.Media = func(provider.Request) string { return "no JSON" }
		e.poll(t)
		e.fp.Media = nil
		if p, _ := e.batched(t); p != 0 {
			t.Fatalf("%d files still in a batch", p)
		}
		e.work(t, 3)
		e.state(t, "old.video", "done")
		if state, _ := e.why(t, "old.cover"); state != "skipped" {
			t.Fatalf("the cover is %s", state)
		}
		if n := e.count(t, `SELECT count(*) FROM analysis.provider_requests WHERE lane = 'realtime' AND model <> 'whisper-1' AND cost_usd > 0 AND route = 'video'`); n == 0 {
			t.Fatal("the video wasn't read in real time")
		}
	})
	t.Run("refused", func(t *testing.T) {
		e := newCoverEnv(t, func(c *config.Analysis) {
			for name, r := range c.Routes {
				r.FallbackProvider = ""
				c.Routes[name] = r
			}
		})
		e.add(t, "old.cover", "old.video")
		e.work(t, 2)
		e.w.SendBatch(ctx, 0)
		e.fp.Refuse = func(req provider.Request) bool { return len(req.Images) > 1 }
		e.poll(t)
		e.state(t, "old.video", "skipped")
		e.work(t, 2)
		e.w.SendBatch(ctx, 0)
		e.poll(t)
		e.state(t, "old.cover", "done")
	})
	t.Run("not sent", func(t *testing.T) {
		e := newCoverEnv(t, nil)
		e.fp.Submitting = func(int64, int) error { return &provider.Error{Status: 400, Err: errors.New("no")} }
		e.add(t, "old.cover", "old.video")
		e.work(t, 2)
		e.w.SendBatch(ctx, 0)
		if p, b := e.batched(t); p != 0 || b != 0 {
			t.Fatalf("%d files in %d batches", p, b)
		}
		if n := e.count(t, `SELECT count(*) FROM analysis.media_jobs WHERE state = 'pending' AND lease_until IS NULL AND batch_request IS NULL AND tries = 0`); n != 2 {
			t.Fatalf("%d files given back, want both", n)
		}
	})
	t.Run("no money", func(t *testing.T) {
		e := newCoverEnv(t, nil)
		e.add(t, "old.cover", "old.video")
		e.work(t, 2)
		e.w.SendBatch(ctx, 0)
		e.fp.Fail = func(provider.Request) error { return errors.Join(provider.ErrNoCredit) }
		e.poll(t)
		if n := e.count(t, `SELECT count(*) FROM analysis.media_jobs WHERE state = 'pending' AND lease_until IS NULL AND batch_request IS NULL AND NOT batch_off`); n != 2 {
			t.Fatalf("%d files wait for the money, want both", n)
		}
	})
}
