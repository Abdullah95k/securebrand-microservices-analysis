package media_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/media"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/fake"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// batchEnv is a worker with batches of pictures on, a new post and an old
// one, and the provider's batch API.
type batchEnv struct {
	st   *store.Store
	w    *media.Worker
	fp   *fake.Provider
	objs *counting
	dir  string
}

func newBatchEnv(t *testing.T, edit func(*config.Analysis)) batchEnv {
	t.Helper()
	dir := t.TempDir()
	st, w, fp, objs := setupWith(t, func(c *config.Analysis) {
		c.Comments.SampleShare, c.History.After = 1, 72*time.Hour
		c.Media.RecentFirst = 0
		c.Media.Batch.Enabled = true
		c.Media.Video.TempDir = dir
		if edit != nil {
			edit(c)
		}
	})
	w.P.Providers.Add("fake", fp, true, 0)
	e := batchEnv{st: st, w: w, fp: fp, objs: &counting{objects: objs}, dir: dir}
	w.Objects = e.objs
	now := time.Now().UTC().Truncate(time.Second)
	var items []*core.Item
	for id, age := range map[string]time.Duration{"tt:post:new": time.Hour, "tt:post:old": 40 * 24 * time.Hour} {
		items = append(items, &core.Item{ContentID: id, Platform: "tiktok", Kind: core.KindPost, SourceID: "tt:account:1", ThreadID: id,
			CreatedAt: now.Add(-age), ObservedAt: now, Text: "نص", Status: core.StatusVisible, Version: 1})
	}
	if _, err := st.Ingest(context.Background(), items, w.P.Plan); err != nil {
		t.Fatal(err)
	}
	return e
}

// announce queues pictures, each its own unless sha says otherwise, of the
// old post, or of the new one when their ID starts with "new".
func (e batchEnv) announce(t *testing.T, sha string, ids ...string) {
	t.Helper()
	var jobs []*core.MediaJob
	for _, id := range ids {
		j := contractJob(id, "content", sha, 72*time.Hour)
		j.OwnerContentID = "tt:post:old"
		if strings.HasPrefix(id, "new") {
			j.OwnerContentID = "tt:post:new"
		}
		e.objs.objects["b/"+id] = pngBytes(t, 100+len(e.objs.objects), 100)
		jobs = append(jobs, j)
	}
	if _, err := e.st.InsertMediaJobs(context.Background(), jobs, "analysis"); err != nil {
		t.Fatal(err)
	}
}

// work looks at n files.
func (e batchEnv) work(t *testing.T, n int) {
	t.Helper()
	for range n {
		if _, err := e.w.Once(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func (e batchEnv) poll(t *testing.T) {
	t.Helper()
	if err := e.w.PollBatches(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func (e batchEnv) state(t *testing.T, id, want string) {
	t.Helper()
	if state, _, _ := due(t, e.st, id); state != want {
		t.Errorf("%s: %s, want %s", id, state, want)
	}
}

func (e batchEnv) count(t *testing.T, sql string, args ...any) (n int) {
	t.Helper()
	if err := e.st.DB.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// wake makes every file that waits due.
func (e batchEnv) wake(t *testing.T) {
	t.Helper()
	if _, err := e.st.DB.Exec(context.Background(), `UPDATE analysis.media_jobs SET not_before = now()`); err != nil {
		t.Fatal(err)
	}
}

// together takes one file, and another while the provider reads the first,
// which then fails if fail says so.
func (e batchEnv) together(t *testing.T, fail bool) {
	t.Helper()
	reading, second := make(chan struct{}), make(chan struct{})
	var asked atomic.Bool
	e.fp.Fail = func(provider.Request) error {
		if asked.Swap(true) {
			return nil
		}
		close(reading)
		<-second
		if fail {
			return errors.New("no answer")
		}
		return nil
	}
	done := make(chan error)
	go func() {
		_, err := e.w.Once(context.Background())
		done <- err
	}()
	<-reading
	e.work(t, 1)
	close(second)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// batched and sent are the pictures in a batch, and the batches sent.
func (e batchEnv) batched(t *testing.T) (pictures, sent int) {
	t.Helper()
	b, p, err := e.st.MediaBatches(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return int(p), int(b)
}

// TestOldPicturesInBatches: with batches on, an old post's picture goes into
// one and a new post's in real time. Nothing is acknowledged before the
// answer, which is stored and costed as any other, at half the price, and
// collected also with batches off again.
func TestOldPicturesInBatches(t *testing.T) {
	e := newBatchEnv(t, nil)
	ctx := context.Background()
	e.announce(t, "", "new", "old1", "old2")
	e.work(t, 3)
	e.state(t, "new", "done")
	e.state(t, "old1", "pending")
	if p, b := e.batched(t); p != 2 || b != 0 || e.fp.Calls() != 1 {
		t.Fatalf("%d pictures in a batch, %d sent, %d answered; want 2, none, the new post's", p, b, e.fp.Calls())
	}
	e.work(t, 1) // nothing due: a picture in a batch isn't taken again
	if a := contractAcks(t, e.st); len(a) != 1 {
		t.Fatalf("acknowledged: %v, want the new post's", a)
	}
	// What is under way counts against the day's money.
	if spend, err := e.st.SpendByRoute(ctx, time.Now().Add(-time.Hour)); err != nil || len(spend) != 1 || spend[0].Requests != 2 || spend[0].InFlight <= 0 {
		t.Fatalf("spend %+v, %v; want two requests under way", spend, err)
	}
	e.w.SendBatch(ctx, time.Hour)
	if _, b := e.batched(t); b != 0 {
		t.Fatal("sent before its time")
	}
	e.w.SendBatch(ctx, 0)
	if p, b := e.batched(t); p != 2 || b != 1 {
		t.Fatalf("%d pictures in %d batches, want 2 in 1", p, b)
	}
	// The text lanes leave it alone.
	if open, err := e.st.OpenBatchCount(ctx); err != nil || open != 0 {
		t.Fatalf("%d open batches of text, %v", open, err)
	}
	if err := e.w.P.PollBatches(ctx); err != nil {
		t.Fatal(err)
	}
	e.state(t, "old1", "pending")

	e.w.Cfg.Batch.Enabled = false
	e.poll(t)
	for _, id := range []string{"old1", "old2"} {
		e.state(t, id, "done")
	}
	if p, b := e.batched(t); p != 0 || b != 0 {
		t.Fatalf("%d pictures in %d batches after collecting", p, b)
	}
	if a := contractAcks(t, e.st); len(a) != 3 {
		t.Fatalf("acknowledged: %v, want all", a)
	}
	var desc, prompt string
	if err := e.st.DB.QueryRow(ctx, `SELECT description, prompt_version FROM analysis.media_analyses WHERE media_id = 'old1'`).Scan(&desc, &prompt); err != nil {
		t.Fatal(err)
	}
	if desc == "" || prompt != e.w.P.MediaParts().PromptVersion() {
		t.Fatalf("stored %q, prompt %q", desc, prompt)
	}
	var live, half float64
	if err := e.st.DB.QueryRow(ctx, `SELECT max(cost_usd) FILTER (WHERE lane = 'realtime'), max(cost_usd) FILTER (WHERE lane = 'batch')
		FROM analysis.provider_requests WHERE status = 'done'`).Scan(&live, &half); err != nil {
		t.Fatal(err)
	}
	if live <= 0 || math.Abs(half/live-0.5) > 0.05 {
		t.Fatalf("real time %v, batch %v; want half", live, half)
	}
	e.poll(t) // nothing left, nothing twice
	if a := contractAcks(t, e.st); len(a["old1"]) != 1 {
		t.Fatalf("old1 acknowledged %d times", len(a["old1"]))
	}
	// Off: an old post's picture goes in real time again.
	e.announce(t, "", "old3")
	e.work(t, 1)
	e.state(t, "old3", "done")
}

// TestPicturesThatAreNoNewsInBatches: with media.batch.after the picture of a
// post that old goes into a batch, and one without a post once it has waited
// that long; news doesn't.
func TestPicturesThatAreNoNewsInBatches(t *testing.T) {
	e := newBatchEnv(t, func(c *config.Analysis) { c.Media.Batch.After = 6 * time.Hour })
	ctx := context.Background()
	e.announce(t, "", "new1", "alone1", "alone2")
	if _, err := e.st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET owner_content_id = 'tt:post:none' WHERE media_id LIKE 'alone%'`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET received_at = now() - interval '7 hours' WHERE media_id = 'alone2'`); err != nil {
		t.Fatal(err)
	}
	e.work(t, 3)
	e.state(t, "new1", "done")
	e.state(t, "alone1", "done")
	if p, _ := e.batched(t); p != 1 {
		t.Fatalf("%d pictures in a batch, want the one that has waited 7 hours", p)
	}
	// The same post once it is that old (it is an hour old now).
	e.w.Cfg.Batch.After = 59 * time.Minute
	e.announce(t, "", "new2")
	e.work(t, 1)
	if p, _ := e.batched(t); p != 2 {
		t.Fatalf("%d pictures in a batch, want that of the post old enough too", p)
	}
	e.w.SendBatch(ctx, 0)
	e.poll(t)
	e.state(t, "alone2", "done")
	e.state(t, "new2", "done")
}

// TestBatchSentWhenFull: a batch goes out by itself when it holds
// max_requests pictures or max_bytes; its file leaves nothing behind. While
// max_open are open, pictures wait without losing a try, but for one near its
// deadline.
func TestBatchSentWhenFull(t *testing.T) {
	var sizes []int
	e := newBatchEnv(t, func(c *config.Analysis) {
		c.Media.Batch.MaxRequests, c.Media.Batch.MaxOpen = 2, 2
	})
	e.fp.Submitting = func(size int64, n int) error { sizes = append(sizes, n); return nil }
	e.announce(t, "", "a", "b", "c")
	e.work(t, 3)
	if p, b := e.batched(t); p != 3 || b != 1 || !slices.Equal(sizes, []int{2}) {
		t.Fatalf("%d pictures, %d batches sent of %v", p, b, sizes)
	}
	e.w.Cfg.Batch.MaxBytes = 1
	e.announce(t, "", "d")
	e.work(t, 1)
	if _, b := e.batched(t); b != 2 || !slices.Equal(sizes, []int{2, 2}) {
		t.Fatalf("%d batches sent of %v", b, sizes)
	}
	if left, err := os.ReadDir(e.dir); err != nil || len(left) != 0 {
		t.Fatalf("left on disk: %v, %v", left, err)
	}
	e.announce(t, "", "waits", "due")
	if _, err := e.st.DB.Exec(context.Background(), `UPDATE analysis.media_jobs SET delete_after = now() + interval '1 hour' WHERE media_id = 'due'`); err != nil {
		t.Fatal(err)
	}
	e.work(t, 2)
	if state, tries, in := due(t, e.st, "waits"); state != "pending" || tries != 0 || in < 9*time.Minute {
		t.Fatalf("waits: %s, %d tries, due in %v", state, tries, in)
	}
	if p, b := e.batched(t); p != 5 || b != 3 {
		t.Fatalf("%d pictures in %d batches, want the one near its deadline sent too", p, b)
	}
}

// TestBatchNotSent: a batch the provider won't take gives its pictures back,
// without a try lost, nothing spent or acknowledged.
func TestBatchNotSent(t *testing.T) {
	e := newBatchEnv(t, nil)
	e.fp.Submitting = func(int64, int) error { return &provider.Error{Status: 400, Err: errors.New("no")} }
	e.announce(t, "", "a", "b")
	e.work(t, 2)
	e.w.SendBatch(context.Background(), 0)
	for _, id := range []string{"a", "b"} {
		if state, tries, in := due(t, e.st, id); state != "pending" || tries != 0 || in < 9*time.Minute {
			t.Fatalf("%s: %s, %d tries, due in %v", id, state, tries, in)
		}
	}
	if p, b := e.batched(t); p != 0 || b != 0 {
		t.Fatalf("%d pictures in %d batches", p, b)
	}
	if usd, err := e.st.SpentSince(context.Background(), time.Now().Add(-time.Hour), core.RouteImage); err != nil || usd != 0 {
		t.Fatalf("spent %v, %v", usd, err)
	}
	// Taken the next time, they go again.
	e.fp.Submitting = nil
	if _, err := e.st.DB.Exec(context.Background(), `UPDATE analysis.media_jobs SET not_before = now()`); err != nil {
		t.Fatal(err)
	}
	e.work(t, 2)
	e.w.SendBatch(context.Background(), 0)
	e.poll(t)
	e.state(t, "a", "done")
}

// TestBatchRefusedForCredit: a picture whose request in a batch is refused
// because the account has no credit waits with every try, for another batch:
// it isn't sent alone at twice the price.
func TestBatchRefusedForCredit(t *testing.T) {
	e := newBatchEnv(t, nil)
	e.announce(t, "", "a", "b")
	e.work(t, 2)
	e.w.SendBatch(context.Background(), 0)
	e.fp.Fail = func(provider.Request) error {
		return &provider.Error{NoCredit: true, Err: errors.New("credit balance is too low")}
	}
	e.poll(t)
	if n := e.count(t, `SELECT count(*) FROM analysis.media_jobs WHERE NOT batch_off AND state = 'pending' AND tries = 0
		AND batch_request IS NULL AND not_before > now() + interval '20 minutes'`); n != 2 {
		t.Fatalf("%d pictures wait for another batch, want 2", n)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.provider_requests WHERE status = 'failed' AND cost_usd IS NULL`); n != 2 {
		t.Fatalf("%d requests closed, want 2", n)
	}
	if !e.w.P.Providers.NoCredit(e.w.P.Cfg.Routes[core.RouteImage].Provider) {
		t.Fatal("the provider isn't known to have no credit")
	}
}

// TestDeletedWhileInBatch: a file deleted before its batch is accepted is
// gone, as any other; one deleted after it still gets its result.
func TestDeletedWhileInBatch(t *testing.T) {
	e := newBatchEnv(t, nil)
	ctx := context.Background()
	gone := func(id string) int {
		t.Helper()
		delete(e.objs.objects, "b/"+id)
		n, err := e.st.MediaGone(ctx, []*core.MediaGone{{MediaID: id, Reason: "ttl"}})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	e.announce(t, "", "before", "after")
	e.work(t, 2)
	if gone("before") != 1 {
		t.Fatal("deleted before its batch was accepted: want gone")
	}
	e.state(t, "before", "gone")
	e.w.SendBatch(ctx, 0)
	if gone("after") != 0 {
		t.Fatal("deleted after its batch was accepted: want kept")
	}
	e.poll(t)
	// The first was in the file all the same: its answer is paid for, and
	// stored.
	e.state(t, "before", "done")
	e.state(t, "after", "done")
}

// TestBatchAnswerNotUsable: a picture whose batch gives an error, no answer
// or one that can't be read is read alone in real time, with all its tries.
// An answer costs what it costs; none costs nothing.
func TestBatchAnswerNotUsable(t *testing.T) {
	e := newBatchEnv(t, nil)
	ctx := context.Background()
	e.announce(t, "", "error", "garbled")
	e.work(t, 2)
	e.w.SendBatch(ctx, 0)
	var once sync.Once
	e.fp.Fail = func(provider.Request) (err error) {
		once.Do(func() { err = &provider.Error{Retryable: true, Err: errors.New("overloaded")} })
		return err
	}
	e.fp.Media = func(provider.Request) string { return "not json" }
	e.poll(t)
	if p, b := e.batched(t); p != 0 || b != 0 {
		t.Fatalf("%d pictures in %d batches", p, b)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.media_jobs WHERE batch_off AND state = 'pending' AND tries = 0 AND not_before <= now()`); n != 2 {
		t.Fatalf("%d pictures go alone, want 2", n)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.provider_requests WHERE status = 'failed' AND cost_usd IS NULL`); n != 1 {
		t.Fatalf("%d requests without an answer, want 1", n)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.provider_requests WHERE status = 'done' AND cost_usd > 0`); n != 1 {
		t.Fatalf("%d answers paid for, want 1", n)
	}
	e.fp.Fail, e.fp.Media = nil, nil
	e.work(t, 2)
	e.state(t, "error", "done")
	e.state(t, "garbled", "done")
	if n := e.count(t, `SELECT count(*) FROM analysis.provider_requests WHERE lane = 'realtime'`); n != 2 {
		t.Fatalf("%d in real time, want 2", n)
	}
}

// TestTwinOfPictureInBatch: the same picture under another ID waits while the
// first is in a batch, and takes over its result.
func TestTwinOfPictureInBatch(t *testing.T) {
	e := newBatchEnv(t, nil)
	sha := strings.Repeat("ab", 32)
	e.announce(t, sha, "one")
	e.work(t, 1)
	e.announce(t, sha, "two")
	e.work(t, 1)
	if state, tries, in := due(t, e.st, "two"); state != "pending" || tries != 0 || in < 29*time.Minute || e.objs.fetches != 1 {
		t.Fatalf("two: %s, %d tries, due in %v, %d fetched", state, tries, in, e.objs.fetches)
	}
	e.w.SendBatch(context.Background(), 0)
	e.poll(t)
	if _, err := e.st.DB.Exec(context.Background(), `UPDATE analysis.media_jobs SET not_before = now()`); err != nil {
		t.Fatal(err)
	}
	e.work(t, 1)
	if n := e.count(t, `SELECT count(*) FROM analysis.media_analyses WHERE media_id = 'two' AND reused_from = 'one'`); n != 1 || e.fp.Calls() != 1 {
		t.Fatalf("%d reused, %d answered", n, e.fp.Calls())
	}
}

// TestSameFileAtOnce: two copies of one picture taken at the same moment (a
// carousel's own and the first one in it) are paid for once, in real time and in
// a batch: the second waits while the first is read, and takes over its result.
// So it does when the first couldn't be read: it is then read itself.
func TestSameFileAtOnce(t *testing.T) {
	ctx := context.Background()
	sha := strings.Repeat("cd", 32)
	t.Run("real time", func(t *testing.T) {
		e := newBatchEnv(t, nil)
		e.announce(t, sha, "new-1", "new-2")
		e.together(t, false)
		if n := e.count(t, `SELECT count(*) FROM analysis.media_jobs WHERE state = 'pending' AND tries = 0
			AND not_before BETWEEN now() AND now() + interval '1 minute'`); n != 1 || e.fp.Calls() != 1 {
			t.Fatalf("%d waiting, %d answered; want 1 and 1", n, e.fp.Calls())
		}
		e.wake(t)
		e.work(t, 1)
		if n := e.count(t, `SELECT count(*) FROM analysis.media_analyses WHERE reused_from IS NOT NULL`); n != 1 || e.fp.Calls() != 1 || e.objs.fetches != 1 {
			t.Fatalf("%d reused, %d answered, %d fetched; want 1 each", n, e.fp.Calls(), e.objs.fetches)
		}
		e.state(t, "new-1", "done")
		e.state(t, "new-2", "done")
	})
	t.Run("the first fails", func(t *testing.T) {
		e := newBatchEnv(t, nil)
		e.announce(t, sha, "new-1", "new-2")
		e.together(t, true)
		e.wake(t)
		e.work(t, 2)
		if n := e.count(t, `SELECT count(*) FROM analysis.media_analyses`); n != 2 || e.fp.Calls() != 2 {
			t.Fatalf("%d results, %d asked; want 2 and 2", n, e.fp.Calls())
		}
	})
	t.Run("batch", func(t *testing.T) {
		e := newBatchEnv(t, nil)
		e.announce(t, sha, "one", "two")
		fetching, second := make(chan struct{}), make(chan struct{})
		e.w.Objects = &held{counting: e.objs, fetching: fetching, second: second}
		done := make(chan error)
		go func() {
			_, err := e.w.Once(ctx)
			done <- err
		}()
		<-fetching
		e.work(t, 1)
		close(second)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		e.wake(t)
		e.work(t, 1) // the first is in the batch now
		e.w.SendBatch(ctx, 0)
		if pictures, sent := e.batched(t); pictures != 1 || sent != 1 {
			t.Fatalf("%d pictures in %d batches, want 1 in 1", pictures, sent)
		}
		e.poll(t)
		e.wake(t)
		e.work(t, 1)
		if n := e.count(t, `SELECT count(*) FROM analysis.media_analyses WHERE reused_from IS NOT NULL`); n != 1 || e.fp.Calls() != 1 {
			t.Fatalf("%d reused, %d answered; want 1 and 1", n, e.fp.Calls())
		}
	})
}

// held is a storage whose first file comes only once second is closed.
type held struct {
	*counting
	taken            atomic.Bool
	fetching, second chan struct{}
}

func (h *held) Fetch(ctx context.Context, bucket, key string, max int64, dst io.Writer) (int64, error) {
	if !h.taken.Swap(true) {
		close(h.fetching)
		<-h.second
	}
	return h.counting.Fetch(ctx, bucket, key, max, dst)
}

// TestErasedWhileInBatch: an account erased while its post's picture is in a
// batch: the result is stored under its replacement, without the codes.
func TestErasedWhileInBatch(t *testing.T) {
	e := newBatchEnv(t, nil)
	ctx := context.Background()
	e.announce(t, "", "pic")
	e.work(t, 1)
	e.w.SendBatch(ctx, 0)
	kept, _ := json.Marshal(store.MediaBatchContext{PromptVersion: "p", Codes: []core.QRCode{{Kind: core.QRPhone, Phone: "+9647700000000"}}})
	if _, err := e.st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET batch_context = $1`, kept); err != nil {
		t.Fatal(err)
	}
	e.st.ErasureMode, e.st.ErasureKey = config.ErasureApply, []byte("test-key-test-key-test-key-test-")
	if _, err := e.st.ErasePersonal(ctx, core.PersonalErasure{RequestID: "r1", Subject: core.ErasureAccount, Platform: "tt",
		SubjectID: "tt:account:1", ReplacementID: "tt:account:erased:0123456789"}, "analysis"); err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.media_jobs WHERE batch_context ? 'codes'`); n != 0 {
		t.Error("the codes stay with the job after the erasure")
	}
	e.poll(t)
	e.state(t, "pic", "done")
	if n := e.count(t, `SELECT count(*) FROM analysis.media_analyses WHERE source_id = 'tt:account:1' OR result ? 'qr_codes'`); n != 0 {
		t.Error("the result names the erased account, or has its codes")
	}
}

// TestStopWhileCollecting: the worker stopped after a picture's result was
// stored and before its request and its batch were closed. The next try
// closes them: the answer is paid for once and the result stored once.
func TestStopWhileCollecting(t *testing.T) {
	e := newBatchEnv(t, nil)
	ctx := context.Background()
	e.announce(t, "", "one", "two")
	e.work(t, 2)
	e.w.SendBatch(ctx, 0)
	e.poll(t)
	paid := func() (n int, usd float64) {
		t.Helper()
		if err := e.st.DB.QueryRow(ctx, `SELECT count(*), coalesce(sum(cost_usd), 0)::float8 FROM analysis.provider_requests WHERE status = 'done'`).Scan(&n, &usd); err != nil {
			t.Fatal(err)
		}
		return n, usd
	}
	n, usd := paid()
	if n != 2 || usd <= 0 {
		t.Fatalf("%d answers paid for with $%f, want 2", n, usd)
	}
	for _, sql := range []string{
		`UPDATE analysis.provider_requests SET status = 'submitted', cost_usd = NULL WHERE content_ids = '{media:two}'`,
		`UPDATE analysis.provider_batches SET status = 'media_open', ended_at = NULL`,
	} {
		if tag, err := e.st.DB.Exec(ctx, sql); err != nil || tag.RowsAffected() != 1 {
			t.Fatal(tag, err)
		}
	}
	e.poll(t)
	if _, b := e.batched(t); b != 0 {
		t.Errorf("%d batches open, want none", b)
	}
	if n2, usd2 := paid(); n2 != n || usd2 != usd {
		t.Errorf("%d answers paid for with $%f, want %d with $%f", n2, usd2, n, usd)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.media_analyses`); n != 2 {
		t.Errorf("%d results, want 2", n)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.media_jobs WHERE state = 'done'`); n != 2 {
		t.Errorf("%d done, want 2", n)
	}
}

// TestRunSendsAndCollectsBatches: the running worker fills, sends and
// collects batches by itself, several workers at once, and sends what it
// holds when it is told to stop.
func TestRunSendsAndCollectsBatches(t *testing.T) {
	e := newBatchEnv(t, func(c *config.Analysis) {
		c.Media.Workers, c.Media.WorkerMemoryMiB = 4, 1
		c.Media.Poll, c.Media.IdlePoll = 10*time.Millisecond, 20*time.Millisecond
		c.Media.Batch.MaxRequests = 5
		c.Batch.PollEvery = time.Second
	})
	var ids []string
	for i := range 12 {
		ids = append(ids, "p"+string(rune('a'+i)))
	}
	e.announce(t, "", ids...)
	e.w.Objects = e.objs.objects // the counter is for one worker
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ended := make(chan error, 1)
	go func() { ended <- e.w.Run(ctx) }()
	wait := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("not reached: " + what)
			}
		}
	}
	// Ten in two full batches, collected; two in the one being filled.
	wait("ten done", func() bool { return e.count(t, `SELECT count(*) FROM analysis.media_jobs WHERE state = 'done'`) == 10 })
	// A picture is done a moment before its batch is closed.
	wait("two in a batch, the full ones closed", func() bool { p, b := e.batched(t); return p == 2 && b == 0 })
	cancel()
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
	if p, b := e.batched(t); p != 2 || b != 1 {
		t.Fatalf("after the stop: %d pictures in %d batches, want the last two sent", p, b)
	}
	e.poll(t)
	if n := e.count(t, `SELECT count(*) FROM analysis.media_jobs WHERE state = 'done'`); n != 12 {
		t.Fatalf("%d done, want all 12", n)
	}
}
