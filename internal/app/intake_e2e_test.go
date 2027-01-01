package app_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"
	mediav1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/media/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// wave sends the intake what collectors do: comments by few people under many
// posts, with everything on that a comment touches.
type wave struct {
	*e2e
	t    *testing.T
	ctx  context.Context
	now  time.Time
	sent int
	// mixed: the comments come from four platforms, by more people, and what a
	// person's name states changes from one to the next.
	mixed bool
}

func newWave(t *testing.T, ctx context.Context) *wave {
	t.Helper()
	e := newE2E(t, ctx, []string{"content"})
	an := &e.cfg.Analysis
	an.Comments.SampleShare, an.Comments.AlwaysTop, an.Comments.MetricsTopic, an.Comments.RankEvery = 0.3, 50, true, time.Hour
	an.Location.Enabled, an.Audience.Enabled = true, true
	st := e.app.Store
	st.CommentShare, st.CommentTop, st.ShortHolds, st.AudienceEdges = 0.3, 50, true, true
	adm := kadm.NewClient(e.prod.Client())
	for _, tp := range []string{topics.ContentPost, topics.ContentComment, topics.ContentMetrics, topics.ContentMediaReady, topics.ContentMediaDeleted} {
		if _, err := adm.CreateTopic(ctx, 6, 1, nil, e.prod.Topic(tp)); err != nil {
			t.Fatal(err)
		}
	}
	return &wave{e2e: e, t: t, ctx: ctx, now: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
}

func (w *wave) readers(workers int) {
	w.cfg.Analysis.Ingest.CommentsApart, w.cfg.Analysis.Ingest.CommentWorkers = workers > 0, max(workers, 1)
}

func (w *wave) env(kind, id, native string, add int64) *contentv1.Envelope {
	e := envelope(kind, id, native, w.now.Add(time.Duration(add)*time.Minute), w.now.UnixMicro()+add)
	e.Platform = id[:2]
	return e
}

func (w *wave) comments(n int) {
	w.t.Helper()
	visible := &contentv1.Status{Availability: contentv1.Availability_AVAILABILITY_VISIBLE}
	for range n {
		w.sent++
		p, name, who := "tt", "زيد البغدادي", w.sent*7%11
		if w.mixed {
			p, who = []string{"fb", "ig", "tt", "yt"}[w.sent%4], rand.IntN(40) // #nosec G404 -- a test's mix
			if rand.IntN(2) == 0 {                                             // #nosec G404 -- a test's mix
				name = "زيد"
			}
		}
		native, post := fmt.Sprint(1000+w.sent), fmt.Sprintf("%s:post:%d", p, w.sent%40)
		id, likes, more := p+":comment:"+native, int64(w.sent%7), int64(w.sent%7+1)
		w.produce(topics.ContentComment, post, &contentv1.Comment{Envelope: w.env("comment", id, native, 0), PostId: post,
			AccountId: fmt.Sprintf("%s:account:%d", p, 900+w.sent%40%5), Author: &contentv1.Author{Account: &contentv1.AccountRef{
				Id: fmt.Sprintf("%s:account:%d", p, 1+who), Handle: fmt.Sprintf("user%d", who), DisplayName: name}},
			Text: &contentv1.Text{Text: fmt.Sprintf("تعليق رقم %d عن الموضوع", w.sent), PlatformLanguage: "ar"}, PublishedAt: published(w.now), Status: visible,
			Counts: &contentv1.Engagement{Likes: &contentv1.Count{Value: &likes}}})
		w.produce(topics.ContentMetrics, post, &contentv1.Metrics{Envelope: w.env("metrics", id, native, 1), TargetKind: "comment", ParentId: post,
			Counts: &contentv1.Engagement{Likes: &contentv1.Count{Value: &more}}})
	}
	if err := w.prod.Client().Flush(w.ctx); err != nil {
		w.t.Fatal(err)
	}
}

// post sends a post and a picture of it.
func (w *wave) post(n int) {
	w.t.Helper()
	native := fmt.Sprint(n)
	id, file := "tt:post:"+native, "tt:media:"+native
	w.produce(topics.ContentPost, id, &contentv1.Post{Envelope: w.env("post", id, native, 0), AccountId: "tt:account:901",
		Text: &contentv1.Text{Text: "عرض جديد", PlatformLanguage: "ar"}, PublishedAt: published(w.now), Status: &contentv1.Status{Availability: contentv1.Availability_AVAILABILITY_VISIBLE}})
	w.produce(topics.ContentMediaReady, file, &mediav1.MediaReady{EventId: "evt-" + file, Platform: "tt", MediaId: file, OwnerId: id, OwnerKind: "post",
		AccountId: "tt:account:901", Type: contentv1.MediaType_MEDIA_TYPE_IMAGE, Role: contentv1.MediaRole_MEDIA_ROLE_CONTENT,
		Object:   &mediav1.StorageObject{Bucket: "media", Key: native + ".png", SizeBytes: 100, Sha256: fmt.Sprintf("%064d", n)},
		StoredAt: timestamppb.New(w.now), DeleteAfter: timestamppb.New(w.now.Add(72 * time.Hour)), RequiredConsumers: []string{store.ContractConsumer}, Attempt: 1})
	if err := w.prod.Client().Flush(w.ctx); err != nil {
		w.t.Fatal(err)
	}
}

func (w *wave) produce(topic, key string, m proto.Message) {
	w.t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		w.t.Fatal(err)
	}
	w.prod.Client().Produce(w.ctx, &kgo.Record{Topic: w.prod.Topic(topic), Key: []byte(key), Value: b}, nil)
}

// received is how often a comment was stored: a batch read again counts again.
func (w *wave) received() int {
	return count(w.t, w.app, `SELECT coalesce(sum(received), 0) FROM analysis.comment_sample_daily`)
}

// counted are the comments whose later count arrived too.
func (w *wave) counted() int {
	return count(w.t, w.app, fmt.Sprintf(`SELECT count(*) FROM analysis.comment_ranks WHERE counted_at > '%s'`, w.now.Format(time.RFC3339)))
}

func (w *wave) stored(post int) bool {
	return count(w.t, w.app, fmt.Sprintf(`SELECT (SELECT count(*) FROM analysis.content_items WHERE content_id = 'tt:post:%d')
		+ (SELECT count(*) FROM analysis.media_jobs WHERE media_id = 'tt:media:%d')`, post, post)) == 2
}

// TestIntakeReadersShareTheGroup: with the comments apart and back again, as
// the setting is turned on and off, each record is stored once: the readers
// are in the same consumer group, so they go on where the last ones stopped.
func TestIntakeReadersShareTheGroup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	w := newWave(t, ctx)
	for round, workers := range []int{0, 4, 1, 0} {
		w.readers(workers)
		w.comments(300)
		w.post(1000 + round)
		stop := w.run(t, ctx, "ingest")
		waitFor(t, ctx, func() bool { return w.received() >= w.sent && w.counted() == w.sent && w.stored(1000+round) })
		stop()
		if got := w.received(); got != w.sent {
			t.Fatalf("round %d (%d workers): %d comments stored, %d sent: some were read again", round, workers, got, w.sent)
		}
	}
	// A held comment read later as one of its post's top ones is in both.
	if n := count(t, w.app, `SELECT count(*) FROM (SELECT content_id FROM analysis.comment_holds
		UNION SELECT content_id FROM analysis.content_items WHERE kind <> 'post') c`); n != w.sent {
		t.Errorf("%d comments in the database, %d sent", n, w.sent)
	}
	if n := count(t, w.app, `SELECT count(*) FROM analysis.audience_comments`); n != w.sent {
		t.Errorf("%d comments in the network, %d sent", n, w.sent)
	}
}

// TestPostsAndFilesPassStuckComments: while no comment can be stored, posts
// and their files come in all the same.
func TestPostsAndFilesPassStuckComments(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	w := newWave(t, ctx)
	w.readers(2)
	lock, err := w.app.DB.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback(context.Background()) }()
	if _, err := lock.Exec(ctx, `LOCK TABLE analysis.comment_sample_daily IN EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	w.comments(200)
	defer w.run(t, ctx, "ingest")()
	waitFor(t, ctx, func() bool { return testutil.ToFloat64(ametrics.IngestDelay.WithLabelValues("comments")) > 0 })
	w.post(1000)
	waitFor(t, ctx, func() bool { return w.stored(1000) })
	if n := w.received(); n != 0 {
		t.Fatalf("%d comments stored: they weren't stuck, the test shows nothing", n)
	}
	if err := lock.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, ctx, func() bool { return w.received() == w.sent && w.counted() == w.sent })
	// Nothing waits any more, and the gauge says so.
	waitFor(t, ctx, func() bool { return testutil.ToFloat64(ametrics.IngestDelay.WithLabelValues("comments")) == 0 })
}

// TestWorkerRetriesItsOwnShare: what one worker can't store doesn't make the
// others store theirs again.
func TestWorkerRetriesItsOwnShare(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	w := newWave(t, ctx)
	w.readers(4)
	w.comments(400)
	for _, q := range []string{`CREATE FUNCTION analysis.test_refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'not now'; END $$`,
		`CREATE TRIGGER test_refuse BEFORE INSERT ON analysis.comment_ranks FOR EACH ROW WHEN (NEW.content_id = 'tt:comment:1007') EXECUTE FUNCTION analysis.test_refuse()`} {
		if _, err := w.app.DB.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	defer w.run(t, ctx, "ingest")()
	waitFor(t, ctx, func() bool { return w.received() > w.sent/2 })
	time.Sleep(5 * time.Second) // two more tries
	if n := w.received(); n >= w.sent {
		t.Fatalf("%d of %d comments stored: nothing was refused, the test shows nothing", n, w.sent)
	}
	if _, err := w.app.DB.Exec(ctx, `DROP TRIGGER test_refuse ON analysis.comment_ranks`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, ctx, func() bool { return w.received() >= w.sent && w.counted() == w.sent })
	if n := w.received(); n != w.sent {
		t.Errorf("%d comments stored, %d sent: a share was stored twice", n, w.sent)
	}
}

// TestWorkersNeverBlockEachOther: comments of four platforms under many posts,
// by few people whose names state now a place and now nothing, stored by four
// workers: each share is stored at its first try, and PostgreSQL ends nobody's
// wait (40P01).
func TestWorkersNeverBlockEachOther(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	w := newWave(t, ctx)
	w.mixed = true
	w.readers(4)
	before := testutil.ToFloat64(ametrics.IngestRetries.WithLabelValues("comments"))
	defer w.run(t, ctx, "ingest")()
	for range 8 {
		w.comments(800)
		waitFor(t, ctx, func() bool { return w.received() >= w.sent })
	}
	waitFor(t, ctx, func() bool { return w.counted() == w.sent })
	if n := testutil.ToFloat64(ametrics.IngestRetries.WithLabelValues("comments")) - before; n != 0 {
		t.Errorf("%v shares were stored at a second try", n)
	}
	if n := count(t, w.app, `SELECT deadlocks FROM pg_stat_database WHERE datname = current_database()`); n != 0 {
		t.Errorf("%d deadlocks", n)
	}
	if n := w.received(); n != w.sent {
		t.Errorf("%d comments counted, %d sent", n, w.sent)
	}
	if n := count(t, w.app, `SELECT count(*) FROM analysis.comment_sample_daily`); n != 4 {
		t.Errorf("%d platforms counted, want 4", n)
	}
}
