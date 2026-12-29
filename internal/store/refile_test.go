package store

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// refileItem is a contract record of the page fb:account:777002, or of a
// comment on its post thread.
func refileItem(id, kind, thread, text string, at time.Time) *core.Item {
	const page = "fb:account:777002"
	it := &core.Item{ContentID: id, Platform: "facebook", Kind: kind, SourceID: page, AuthorID: page, AuthorKey: []byte(page), AuthorIsSource: true,
		ThreadID: thread, CreatedAt: at, ObservedAt: at, Text: text, Status: core.StatusVisible, Version: 1}
	if kind != core.KindPost {
		it.AuthorID, it.AuthorKey, it.AuthorIsSource, it.ParentID = "fb:account:333", []byte("fb:account:333"), false, thread
	}
	return it
}

func storeResult(t *testing.T, s *Store, it *core.Item) {
	t.Helper()
	if st, err := s.WriteResults(context.Background(), []ItemResult{{Item: *it, Route: core.RouteComment, InputHash: it.InputHash(),
		Result: core.Result{Sentiment: "neutral", Entities: []core.Entity{{ID: "asiacell", Name: "Asiacell", Type: "brand", Sentiment: "neutral"}}},
		Prov:   core.Provenance{Provider: "p", Model: "m", AnalyzedAt: time.Now()}}}, RequestOutcome{}); err != nil || st.Written != 1 {
		t.Fatalf("%s: %+v %v", it.ContentID, st, err)
	}
}

// TestRefiledPost: a post stored under its page's own number, read again
// under its real ID, takes that ID with its analysis, comments (held ones
// too) and files: nothing is analysed again, counted twice or lost, and
// what named the old ID is published again. An older record of it, later,
// is the same post.
func TestRefiledPost(t *testing.T) {
	s := testStore(t)
	testenv.VersionsFromOne(t, s.DB)
	s.CommentTop = 5
	ctx := context.Background()
	const filed, realID, second = "fb:post:777002", "fb:post:9101", "fb:post:9102"
	at := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	post := refileItem(filed, core.KindPost, filed, "عرض جديد", at)
	c1, c2 := refileItem("fb:comment:11", core.KindComment, filed, "شكرا", at), refileItem("fb:comment:12", core.KindComment, filed, "غالي", at)
	reply := refileItem("fb:comment:13", core.KindReply, filed, "نعم", at)
	reply.ParentID = c1.ContentID
	// Another post of the page in the same second, under its own ID.
	other := refileItem(second, core.KindPost, second, "منشور آخر", at)
	if _, err := s.Ingest(ctx, []*core.Item{post, c1, c2, reply}, plan); err != nil {
		t.Fatal(err)
	}
	for _, it := range []*core.Item{post, c1, reply} {
		storeResult(t, s, it)
	}
	photo := core.MediaJob{MediaID: "fb:media:21", OwnerContentID: filed, Platform: "facebook", SourceID: post.SourceID, Kind: "image",
		Role: "content", Bucket: "b", Key: "1", AckFormat: core.AckContract}
	if _, err := s.InsertMediaJobs(ctx, []*core.MediaJob{&photo}, ContractConsumer); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishMedia(ctx, MediaResult{Job: photo, OwnerTime: at, Consumer: ContractConsumer, Result: core.MediaResult{Description: "صورة"},
		Prov: core.Provenance{Provider: "p", Model: "m", Route: core.RouteImage, AnalyzedAt: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	held := refileItem("fb:comment:19", core.KindComment, filed, "محفوظ", at)
	rec, _ := json.Marshal(held)
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.comment_holds (content_id, created_at, platform, post_id, source_id, author_key, version, observed_at, item)
		VALUES ($1, $2, 'facebook', $3, $4, $5, 1, $2, $6)`, held.ContentID, at, filed, held.SourceID, held.AuthorKey, rec); err != nil {
		t.Fatal(err)
	}
	hold(t, s, refileItem("fb:comment:20", core.KindComment, filed, "محفوظ", at), false, true) // its record is short
	if _, err := s.UpsertCommentCounts(ctx, []core.CommentCounts{{ContentID: c1.ContentID, PostID: filed, Platform: "facebook", Score: 7, ObservedAt: at}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.provider_requests (request_id, route, lane, provider, model, items, content_ids, status)
		VALUES (gen_random_uuid(), 'post', 'batch', 'p', 'm', 2, ARRAY['fb:post:1', $1], 'submitted')`, filed); err != nil {
		t.Fatal(err)
	}
	// Its old top comments wait for room (setTopsAside).
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.comment_rank_later (post_id) VALUES ($1)`, filed); err != nil {
		t.Fatal(err)
	}

	// The other post isn't it, and leaves it alone.
	if st, err := s.Ingest(ctx, []*core.Item{other}, plan); err != nil || st.New != 1 || st.Refiled != 0 {
		t.Fatalf("another post of that second: %+v %v", st, err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.content_items WHERE content_id = $1 AND text = 'عرض جديد'`, filed); n != 1 {
		t.Fatal("the other post took the stored one's place")
	}

	// Read again under its real ID.
	again := refileItem(realID, core.KindPost, realID, "عرض جديد", at)
	again.Version, again.ObservedAt = 2, at.Add(time.Hour)
	st, err := s.Ingest(ctx, []*core.Item{again}, plan)
	if err != nil || st.Refiled != 1 || st.New != 0 || st.Unchanged != 1 {
		t.Fatalf("read again: %+v %v", st, err)
	}
	if n := rowsNaming(t, s, filed); len(n) != 0 {
		t.Fatalf("rows still name the page's number: %v", n)
	}
	for q, want := range map[string]int{
		`SELECT count(*) FROM analysis.content_items WHERE thread_id = '` + realID + `'`:                                                      4,
		`SELECT count(*) FROM analysis.content_items WHERE content_id = 'fb:comment:13' AND parent_id = 'fb:comment:11'`:                      1,
		`SELECT count(*) FROM analysis.analyses WHERE content_id = '` + realID + `' AND is_current AND version = 2`:                           1,
		`SELECT count(*) FROM analysis.analysis_queue WHERE content_id = '` + realID + `'`:                                                    0,
		`SELECT count(*) FROM analysis.analysis_queue WHERE content_id = 'fb:comment:12' AND thread_id = '` + realID + `'`:                    1,
		`SELECT count(*) FROM analysis.comment_holds WHERE post_id = '` + realID + `' AND item->>'ParentID' = '` + realID + `'`:               2,
		`SELECT count(*) FROM analysis.comment_ranks WHERE post_id = '` + realID + `' AND score = 7`:                                          1,
		`SELECT count(*) FROM analysis.comment_rank_later WHERE post_id = '` + realID + `'`:                                                   1,
		`SELECT count(*) FROM analysis.media_analyses WHERE owner_content_id = '` + realID + `'`:                                              1,
		`SELECT count(*) FROM analysis.provider_requests WHERE content_ids = ARRAY['fb:post:1', '` + realID + `']`:                            1,
		`SELECT count(DISTINCT content_id) FROM analysis.entity_mentions WHERE content_id IN ('` + realID + `', '` + filed + `') AND ord = 0`: 1,
	} {
		if n := count(t, s, q); n != want {
			t.Errorf("%s: %d, want %d", q, n, want)
		}
	}
	results := func() map[string]*analysisv1.ItemAnalysis {
		out := map[string]*analysisv1.ItemAnalysis{}
		for _, m := range outboxOf(t, s, topics.AnalysisResult, func() *analysisv1.ItemAnalysis { return &analysisv1.ItemAnalysis{} }) {
			if err := conformance.ItemAnalysis(m, conformance.Options{}); err != nil {
				t.Errorf("%s: %v", m.GetContentId(), err)
			}
			out[m.GetContentId()] = m
		}
		return out
	}
	res := results()
	for id, onPost := range map[string]string{realID: "", c1.ContentID: realID, reply.ContentID: realID} {
		if m := res[id]; m == nil || m.GetPostId() != onPost || m.GetProvenance().GetAnalysisVersion() != 2 {
			t.Errorf("%s published again: %+v", id, m)
		}
	}
	if res[filed] != nil {
		t.Error("the old ID's result is still to be sent")
	}
	media := outboxOf(t, s, topics.AnalysisMedia, func() *analysisv1.MediaAnalysis { return &analysisv1.MediaAnalysis{} })
	if len(media) != 1 || media[0].GetOwnerId() != realID || media[0].GetProvenance().GetAnalysisVersion() != 2 {
		t.Errorf("media published again: %+v", media)
	}

	// Its comments sent again under the real ID, as fbs does, and an older
	// record of the post and of a comment: nothing changes.
	resent := refileItem(c1.ContentID, core.KindComment, realID, "شكرا", at)
	old, oldC := refileItem(filed, core.KindPost, filed, "عرض جديد", at), refileItem(c1.ContentID, core.KindComment, filed, "شكرا", at)
	for _, in := range [][]*core.Item{{resent}, {old}, {oldC}} {
		if st, err := s.Ingest(ctx, in, plan); err != nil || st.Stale != 1 || st.New+st.Moved+st.Refiled != 0 {
			t.Fatalf("%s sent again: %+v %v", in[0].ContentID, st, err)
		}
	}
	if n := rowsNaming(t, s, filed); len(n) != 0 {
		t.Fatalf("older records brought the page's number back: %v", n)
	}
}

// TestRefiledComments: a comment stored on one post and sent again on
// another moves there (fbs had filed more than one post under the page's
// number), even as the same reading; held comments and counts too. A record
// that names the page's number never moves it back.
func TestRefiledComments(t *testing.T) {
	s := testStore(t)
	testenv.VersionsFromOne(t, s.DB)
	s.CommentTop = 5
	s.ShortHolds = true
	ctx := context.Background()
	const filed, realID = "fb:post:777002", "fb:post:9201"
	at := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	c := refileItem("fb:comment:31", core.KindComment, filed, "شكرا", at)
	if _, err := s.Ingest(ctx, []*core.Item{c}, plan); err != nil {
		t.Fatal(err)
	}
	storeResult(t, s, c)
	s.CommentShare = 0.000001 // the next one is held
	h := refileItem("fb:comment:32", core.KindComment, filed, "محفوظ", at)
	if st, err := s.Ingest(ctx, []*core.Item{h}, plan); err != nil || st.NotSampled != 1 {
		t.Fatalf("held: %+v %v", st, err)
	}
	counts := core.CommentCounts{ContentID: c.ContentID, PostID: filed, Platform: "facebook", Score: 7, ObservedAt: at}
	if _, err := s.UpsertCommentCounts(ctx, []core.CommentCounts{counts}); err != nil {
		t.Fatal(err)
	}

	c2, h2 := refileItem(c.ContentID, core.KindComment, realID, "شكرا", at), refileItem(h.ContentID, core.KindComment, realID, "محفوظ", at)
	st, err := s.Ingest(ctx, []*core.Item{c2, h2}, plan)
	if err != nil || st.Moved != 1 || st.New != 0 {
		t.Fatalf("sent again: %+v %v", st, err)
	}
	counts.PostID = realID
	if _, err := s.UpsertCommentCounts(ctx, []core.CommentCounts{counts}); err != nil {
		t.Fatal(err)
	}
	check := func(when string) {
		t.Helper()
		for q, want := range map[string]int{
			`SELECT count(*) FROM analysis.content_items WHERE thread_id = $1 AND parent_id = $1`:                       1,
			`SELECT count(*) FROM analysis.comment_holds h WHERE post_id = $1 AND (` + heldItem + `)->>'ThreadID' = $1`: 1,
			`SELECT count(*) FROM analysis.comment_ranks WHERE post_id = $1`:                                            1,
			`SELECT count(*) FROM analysis.comment_rank_todo WHERE post_id = $1`:                                        1,
		} {
			if n := count(t, s, q, realID); n != want {
				t.Errorf("%s: %s: %d, want %d", when, q, n, want)
			}
		}
	}
	check("sent again")
	out := outboxOf(t, s, topics.AnalysisResult, func() *analysisv1.ItemAnalysis { return &analysisv1.ItemAnalysis{} })
	if len(out) != 1 || out[0].GetPostId() != realID || out[0].GetProvenance().GetAnalysisVersion() != 2 {
		t.Errorf("published again: %+v", out)
	}
	old, oldH := *c, *h
	if st, err := s.Ingest(ctx, []*core.Item{&old, &oldH}, plan); err != nil || st.Moved != 0 {
		t.Fatalf("the old records again: %+v %v", st, err)
	}
	check("after the old records")
}
