package app_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/protobuf/types/known/timestamppb"

	fbv1 "github.com/abdullah95k/securebrand-microservices/gen/go/securebrand/fb/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/adapter"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ingest"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/kafka"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// At the queue's cap ingest stops taking comments: they wait in Kafka,
// while posts (few, and their media waits for them) and erasures still get
// through; once the queue drains, the rest arrives.
func TestBackpressurePausesIngest(t *testing.T) {
	db := testenv.Postgres(t)
	brokers := testenv.Kafka(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Kafka.TopicPrefix = testenv.TopicPrefix()
	cfg.Analysis.ConsumerGroup = fmt.Sprintf("sb-analysis-bp-%d", rand.Int64N(1<<30))
	kc := kafka.ClientConfig{Brokers: brokers, ClientID: "bp", TopicPrefix: cfg.Kafka.TopicPrefix}
	a, err := app.New(ctx, cfg, db, kc)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Prepare(ctx, true); err != nil {
		t.Fatal(err)
	}
	prod, err := kafka.NewProducer(kc)
	if err != nil {
		t.Fatal(err)
	}
	defer prod.Close()
	now := time.Now().UTC().Add(-time.Hour)
	obs := &fbv1.Observation{ObservedAt: timestamppb.New(now)}
	const comments = 12
	for i := range comments {
		rec, err := prod.Record(topics.Comment, "1", &fbv1.Comment{Obs: obs, CommentId: int64(100 + i), PostId: 1, PageId: 9,
			PostCreatedAt: timestamppb.New(now), CreatedAt: timestamppb.New(now), Text: fmt.Sprintf("تعليق رقم %d عن الخدمة", i),
			Author: &fbv1.Author{AuthorKey: []byte(fmt.Sprintf("a%d", i))}})
		if err != nil {
			t.Fatal(err)
		}
		if err := prod.ProduceSync(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}

	gate := &ingest.Gate{Max: 4, Resume: 1, Every: 0, Depth: a.Store.QueueDepth}
	postGate := &ingest.Gate{Max: 8, Resume: 1, Every: 0, Depth: a.Store.QueueDepth}
	c, err := ingest.New(ingest.Config{Kafka: kc, Group: cfg.Analysis.ConsumerGroup, Decoder: adapter.NewDecoder([]string{"fb"}),
		Store: a.Store, Plan: a.Pipeline.Plan, Consumer: cfg.Analysis.Media.Consumer, MaxBatch: 2, Linger: 200 * time.Millisecond,
		Gate: gate, PostGate: postGate})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, stop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); _ = c.Run(runCtx) }()
	defer func() { stop(); wg.Wait() }()

	ingested := func() int { return count(t, a, `SELECT count(*) FROM analysis.content_items`) }
	waitFor(t, ctx, func() bool { return testutil.ToFloat64(ametrics.IngestPaused) == 1 })
	held := ingested()
	if depth, _ := a.Store.QueueDepth(ctx); depth < 4 || depth > 4+2 {
		t.Fatalf("paused at queue depth %d, want the cap (4) plus at most one batch (2)", depth)
	}
	time.Sleep(2 * time.Second)
	if got := ingested(); got != held || held >= comments {
		t.Fatalf("ingest went on while full: %d items, then %d (of %d)", held, got, comments)
	}
	// Posts keep flowing while comments wait, up to the post cap (8).
	posted := 0
	postOne := func() {
		t.Helper()
		posted++
		id := int64(1 + posted)
		rec, err := prod.Record(topics.Post, fmt.Sprint(id), &fbv1.Post{Obs: obs, PostId: id, PageId: 9, CreatedAt: timestamppb.New(now),
			Text: fmt.Sprintf("منشور جديد رقم %d عن العروض", id)})
		if err != nil {
			t.Fatal(err)
		}
		if err := prod.ProduceSync(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	posts := func() int { return count(t, a, `SELECT count(*) FROM analysis.content_items WHERE kind = 'post'`) }
	postOne()
	waitFor(t, ctx, func() bool { return posts() == 1 })
	if got := count(t, a, `SELECT count(*) FROM analysis.content_items WHERE kind <> 'post'`); got != held {
		t.Fatalf("comments ingested while full: %d, were %d", got, held)
	}
	// At the post cap, posts wait too.
	for testutil.ToFloat64(ametrics.IngestPostsPaused) == 0 {
		if posted > 20 {
			t.Fatal("posts never paused at the post cap")
		}
		postOne()
		time.Sleep(300 * time.Millisecond)
	}
	before := posts()
	postOne()
	time.Sleep(2 * time.Second)
	if got := posts(); got != before {
		t.Fatalf("posts ingested at the post cap: %d, were %d", got, before)
	}
	// Erasures keep flowing while comments wait.
	rec, err := prod.Record(topics.Erasure, "r1", &fbv1.ErasureEvent{EventId: "r1", RequestId: "r1",
		SubjectType: fbv1.SubjectType_SUBJECT_TYPE_AUTHOR, AuthorKey: []byte("a0")})
	if err != nil {
		t.Fatal(err)
	}
	if err := prod.ProduceSync(ctx, rec); err != nil {
		t.Fatal(err)
	}
	waitFor(t, ctx, func() bool { return count(t, a, `SELECT count(*) FROM analysis.erasures WHERE request_id = 'r1'`) == 1 })
	// The analysis drains the queue (here: by hand); the rest comes in.
	waitFor(t, ctx, func() bool {
		_, _ = db.Exec(ctx, `DELETE FROM analysis.analysis_queue`)
		return ingested() == comments+posted
	})
	t.Logf("paused with %d of %d comments ingested; all %d after the queue drained", held, comments, comments)
}

// With analysis.backpressure.hold_comments nothing waits in Kafka: at the
// queue's cap old comments of the sample are held unread, at the post cap
// new ones too, both counted; once there is room, one sent again is read.
func TestBackpressureHoldsComments(t *testing.T) {
	db := testenv.Postgres(t)
	brokers := testenv.Kafka(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Kafka.TopicPrefix = testenv.TopicPrefix()
	cfg.Analysis.ConsumerGroup = fmt.Sprintf("sb-analysis-bh-%d", rand.Int64N(1<<30))
	// The process's gauges, as another test may have left them.
	ametrics.IngestPaused.Set(0)
	ametrics.IngestPostsPaused.Set(0)
	ametrics.CommentsHolding.Set(0)
	cfg.Analysis.Comments.SampleShare = 1
	kc := kafka.ClientConfig{Brokers: brokers, ClientID: "bh", TopicPrefix: cfg.Kafka.TopicPrefix}
	a, err := app.New(ctx, cfg, db, kc)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Prepare(ctx, true); err != nil {
		t.Fatal(err)
	}
	prod, err := kafka.NewProducer(kc)
	if err != nil {
		t.Fatal(err)
	}
	defer prod.Close()
	now := time.Now().UTC().Add(-time.Hour)
	send := func(id int64, at time.Time) {
		t.Helper()
		rec, err := prod.Record(topics.Comment, "1", &fbv1.Comment{Obs: &fbv1.Observation{ObservedAt: timestamppb.New(now)}, CommentId: id, PostId: 1, PageId: 9,
			PostCreatedAt: timestamppb.New(at), CreatedAt: timestamppb.New(at), Text: fmt.Sprintf("تعليق رقم %d عن الخدمة", id),
			Author: &fbv1.Author{AuthorKey: []byte(fmt.Sprintf("a%d", id))}})
		if err != nil {
			t.Fatal(err)
		}
		if err := prod.ProduceSync(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	c, err := ingest.New(ingest.Config{Kafka: kc, Group: cfg.Analysis.ConsumerGroup, Decoder: adapter.NewDecoder([]string{"fb"}),
		Store: a.Store, Plan: a.Pipeline.Plan, Consumer: cfg.Analysis.Media.Consumer, MaxBatch: 2, Linger: 100 * time.Millisecond,
		Gate:     &ingest.Gate{Max: 4, Resume: 1, Every: 0, Depth: a.Store.QueueDepth},
		PostGate: &ingest.Gate{Max: 10, Resume: 1, Every: 0, Depth: a.Store.QueueDepth}, HoldComments: true})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, stop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); _ = c.Run(runCtx) }()
	defer func() { stop(); wg.Wait() }()
	stored := func(id int64) int {
		return count(t, a, fmt.Sprintf(`SELECT count(*) FROM analysis.content_items WHERE content_id = 'fb:comment:%d'`, id))
	}
	leftOut := func(id int64) int {
		return count(t, a, fmt.Sprintf(`SELECT count(*) FROM analysis.comment_holds WHERE content_id = 'fb:comment:%d' AND left_out AND read_at IS NULL`, id))
	}
	old := now.AddDate(0, 0, -60)

	// With room, an old comment is queued like any other.
	send(100, old)
	waitFor(t, ctx, func() bool { return stored(100) == 1 })
	for id := int64(101); id <= 105; id++ {
		send(id, now)
	}
	waitFor(t, ctx, func() bool { return testutil.ToFloat64(ametrics.CommentsHolding) == 1 && stored(105) == 1 })
	// At the cap: the old one is held, the new one queued.
	send(200, old)
	send(201, now)
	waitFor(t, ctx, func() bool { return stored(201) == 1 && leftOut(200) == 1 })
	if stored(200) != 0 || leftOut(201) != 0 {
		t.Fatalf("at the cap: old stored %d, new held %d; want neither", stored(200), leftOut(201))
	}
	// At the post cap new ones are held as well.
	for id := int64(300); testutil.ToFloat64(ametrics.IngestPostsPaused) == 0; id++ {
		if id > 330 {
			t.Fatal("never at the post cap")
		}
		send(id, now)
		time.Sleep(200 * time.Millisecond)
	}
	send(400, now)
	waitFor(t, ctx, func() bool { return leftOut(400) == 1 })
	if stored(400) != 0 {
		t.Fatal("a new comment of the sample was queued at the post cap")
	}
	if got := testutil.ToFloat64(ametrics.IngestPaused); got != 0 {
		t.Fatalf("ingest_paused %v while nothing waits in Kafka", got)
	}
	left, err := a.Store.CommentsLeftOut(ctx)
	if err != nil || left["facebook"] < 2 {
		t.Fatalf("left out %v (%v), want at least 2 on facebook", left, err)
	}
	// Room again: the same comment sent once more is read, and no longer
	// counts as left out.
	waitFor(t, ctx, func() bool {
		_, _ = db.Exec(ctx, `DELETE FROM analysis.analysis_queue`)
		return testutil.ToFloat64(ametrics.CommentsHolding) == 0 && testutil.ToFloat64(ametrics.IngestPostsPaused) == 0
	})
	send(200, old)
	waitFor(t, ctx, func() bool { return stored(200) == 1 && leftOut(200) == 0 })
}

// With analysis.backpressure.max_waiting_posts posts wait in Kafka by the
// number of posts waiting here: a list full of comments doesn't stop them, and
// then holds back comments only.
func TestPostsWaitByTheirOwnNumber(t *testing.T) {
	t.Run("one reader", func(t *testing.T) { postsWaitByTheirOwnNumber(t, 1) })
	t.Run("comments apart", func(t *testing.T) { postsWaitByTheirOwnNumber(t, 2) })
}

func postsWaitByTheirOwnNumber(t *testing.T, workers int) {
	db := testenv.Postgres(t)
	brokers := testenv.Kafka(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Kafka.TopicPrefix = testenv.TopicPrefix()
	cfg.Analysis.ConsumerGroup = fmt.Sprintf("sb-analysis-bw-%d", rand.Int64N(1<<30))
	// The settings themselves, through the app's own wiring.
	bp := &cfg.Analysis.Backpressure
	bp.MaxQueue, bp.ResumeQueue, bp.MaxQueuePosts, bp.ResumeQueuePosts = 3, 1, 6, 2
	bp.HoldComments, bp.MaxWaitingPosts, bp.ResumeWaitingPosts, bp.CheckEvery = true, 4, 1, 50*time.Millisecond
	cfg.Analysis.Ingest.CommentsApart, cfg.Analysis.Ingest.CommentWorkers = workers > 1, workers
	cfg.Analysis.Comments.SampleShare, cfg.Analysis.Comments.AlwaysTop = 1, 50
	ametrics.IngestPaused.Set(0)
	ametrics.IngestPostsPaused.Set(0)
	ametrics.CommentsHolding.Set(0)
	kc := kafka.ClientConfig{Brokers: brokers, ClientID: "bw", TopicPrefix: cfg.Kafka.TopicPrefix}
	a, err := app.New(ctx, cfg, db, kc)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Prepare(ctx, true); err != nil {
		t.Fatal(err)
	}
	prod, err := kafka.NewProducer(kc)
	if err != nil {
		t.Fatal(err)
	}
	defer prod.Close()
	now := time.Now().UTC().Add(-time.Hour)
	obs := &fbv1.Observation{ObservedAt: timestamppb.New(now)}
	comment := func(id int64) {
		t.Helper()
		rec, err := prod.Record(topics.Comment, "1", &fbv1.Comment{Obs: obs, CommentId: id, PostId: 1, PageId: 9, PostCreatedAt: timestamppb.New(now),
			CreatedAt: timestamppb.New(now), Text: fmt.Sprintf("تعليق رقم %d عن الخدمة", id), Author: &fbv1.Author{AuthorKey: []byte(fmt.Sprintf("a%d", id))}})
		if err != nil {
			t.Fatal(err)
		}
		if err := prod.ProduceSync(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	sent := 0 // posts, all of which come in at last
	post := func(id int64) {
		t.Helper()
		sent++
		rec, err := prod.Record(topics.Post, fmt.Sprint(id), &fbv1.Post{Obs: obs, PostId: id, PageId: 9, CreatedAt: timestamppb.New(now),
			Text: fmt.Sprintf("منشور جديد رقم %d عن العروض", id)})
		if err != nil {
			t.Fatal(err)
		}
		if err := prod.ProduceSync(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	parts, err := a.Components(ctx, []string{"ingest"})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, stop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	for _, f := range parts {
		wg.Add(1)
		go func() { defer wg.Done(); _ = f(runCtx) }()
	}
	defer func() { stop(); wg.Wait() }()
	comments := func() int {
		return count(t, a, `SELECT count(*) FROM analysis.analysis_queue WHERE thread_id <> content_id`)
	}
	posts := func() int { return count(t, a, `SELECT count(*) FROM analysis.content_items WHERE kind = 'post'`) }
	leftOut := func(id int64) bool {
		return count(t, a, fmt.Sprintf(`SELECT count(*) FROM analysis.comment_holds WHERE content_id = 'fb:comment:%d' AND left_out AND read_at IS NULL`, id)) == 1
	}

	// Comments alone fill the list past max_queue_posts: from there they are
	// held, and posts still come in.
	id := int64(100)
	for ; !leftOut(id - 1); id++ {
		if id > 160 {
			t.Fatal("no comment was ever held")
		}
		comment(id)
		waitFor(t, ctx, func() bool {
			return leftOut(id) || count(t, a, fmt.Sprintf(`SELECT count(*) FROM analysis.content_items WHERE content_id = 'fb:comment:%d'`, id)) == 1
		})
	}
	if n := comments(); n < 6 {
		t.Fatalf("comments held at %d in the list, want from 6 on", n)
	}
	post(2)
	waitFor(t, ctx, func() bool { return posts() == 1 })
	if testutil.ToFloat64(ametrics.IngestPostsPaused) != 0 {
		t.Fatal("posts wait although only one is here")
	}
	// Four posts waiting here: the next ones wait in Kafka.
	for pid := int64(3); testutil.ToFloat64(ametrics.IngestPostsPaused) == 0; pid++ {
		if pid > 40 {
			t.Fatal("posts never paused at their own limit")
		}
		post(pid)
		time.Sleep(300 * time.Millisecond)
	}
	if n, err := a.Store.PostsWaiting(ctx); err != nil || n < 4 {
		t.Fatalf("paused with %d posts waiting (%v), want from 4 on", n, err)
	}
	before := posts()
	post(50)
	time.Sleep(time.Second)
	if got := posts(); got != before {
		t.Fatalf("posts came in at their limit: %d, were %d", got, before)
	}
	// The posts are read, the comments not: posts go on, comments stay held.
	if _, err := db.Exec(ctx, `DELETE FROM analysis.analysis_queue WHERE thread_id = content_id OR thread_id IS NULL`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, ctx, func() bool { return posts() == sent && testutil.ToFloat64(ametrics.IngestPostsPaused) == 0 })
	comment(900)
	waitFor(t, ctx, func() bool { return leftOut(900) })
}

// With analysis.backpressure.hold_old_top the ranking leaves old posts' top
// comments held from max_queue on, and reads them once the list is down to
// resume_queue.
func TestRankingWaitsForRoom(t *testing.T) {
	db := testenv.Postgres(t)
	brokers := testenv.Kafka(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Kafka.TopicPrefix = testenv.TopicPrefix()
	bp := &cfg.Analysis.Backpressure
	bp.MaxQueue, bp.ResumeQueue, bp.HoldComments, bp.HoldOldTop, bp.CheckEvery = 3, 1, true, true, time.Nanosecond
	cfg.Analysis.Comments.SampleShare, cfg.Analysis.Comments.AlwaysTop = 0.000001, 50
	a, err := app.New(ctx, cfg, db, kafka.ClientConfig{Brokers: brokers, ClientID: "bo", TopicPrefix: cfg.Kafka.TopicPrefix})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Prepare(ctx, true); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	item := func(kind, id, thread string, at time.Time) *core.Item {
		return &core.Item{ContentID: id, Platform: "facebook", Kind: kind, SourceID: "fb:page:9", ThreadID: thread, ParentID: thread, AuthorKey: []byte(id),
			CreatedAt: at, ObservedAt: now, Text: "نص " + id, Status: core.StatusVisible, Counted: kind != core.KindPost, Score: 5}
	}
	var items []*core.Item
	for i := range 3 {
		id := fmt.Sprintf("fb:post:%d", i+1)
		items = append(items, item(core.KindPost, id, id, now.Add(-time.Hour)))
	}
	items = append(items, item(core.KindComment, "fb:comment:1", "fb:post:1", now.Add(-time.Hour)), item(core.KindComment, "fb:comment:2", "fb:post:77", now.AddDate(0, -2, 0)))
	if st, err := a.Store.Ingest(ctx, items, a.Pipeline.Plan); err != nil || st.New != 3 || st.NotSampled != 2 {
		t.Fatalf("%+v %v", st, err)
	}
	read := func(id string) int {
		return count(t, a, fmt.Sprintf(`SELECT count(*) FROM analysis.content_items WHERE content_id = '%s' AND read_reason = 'top'`, id))
	}
	waits := testutil.ToFloat64(ametrics.CommentTopsWait.WithLabelValues("facebook"))
	for range 2 {
		if err := a.RankComments(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if read("fb:comment:1") != 1 || read("fb:comment:2") != 0 {
		t.Fatalf("a full list: new read %d, old read %d; want the new one only", read("fb:comment:1"), read("fb:comment:2"))
	}
	if n := testutil.ToFloat64(ametrics.CommentTopsWait.WithLabelValues("facebook")) - waits; n != 1 {
		t.Fatalf("%v counted as waiting, want 1", n)
	}
	// Under the limit, but not down to resume_queue: still waiting.
	if _, err := db.Exec(ctx, `DELETE FROM analysis.analysis_queue WHERE content_id IN ('fb:post:1', 'fb:post:2')`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := a.RankComments(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if read("fb:comment:2") != 0 {
		t.Fatal("read before the list was down to resume_queue")
	}
	if _, err := db.Exec(ctx, `DELETE FROM analysis.analysis_queue`); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the first tick brings the post back, the second ranks it
		if err := a.RankComments(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if read("fb:comment:2") != 1 || count(t, a, `SELECT count(*) FROM analysis.comment_rank_later`) != 0 {
		t.Fatal("with room again the old post's top comment wasn't read")
	}
}
