package store

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// rowsNaming counts, over every table of the schema, the rows that hold id
// in any column: as text, in JSON or an array, or in a bytea.
func rowsNaming(t *testing.T, s *Store, id string) map[string]int {
	t.Helper()
	rows, err := s.DB.Query(context.Background(), `SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'analysis' AND c.relkind IN ('r', 'p') AND NOT c.relispartition`)
	if err != nil {
		t.Fatal(err)
	}
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, tb := range tables {
		if n := count(t, s, `SELECT count(*) FROM analysis.`+tb+` t WHERE position($1 IN t::text) > 0 OR position($2 IN t::text) > 0`,
			id, hex.EncodeToString([]byte(id))); n > 0 {
			out[tb] = n
		}
	}
	return out
}

// TestErasePersonalAccountPost: a post fbs filed under its account's own
// number goes with the account's erasure, since its ID names the account.
// The comments on it, held ones too, and its files stay, with their
// analysis, under fb:post:erased:<...>, and are published again so. Nothing
// kept names the old ID, whatever arrives later under it, or was in flight.
func TestErasePersonalAccountPost(t *testing.T) {
	s := testStore(t)
	testenv.VersionsFromOne(t, s.DB)
	s.ErasureKey = []byte(strings.Repeat("k", 32))
	s.ErasureMode = config.ErasureApply
	s.CommentTop = 5
	ctx := context.Background()
	const (
		subject, rep     = "fb:account:777001", "fb:account:erased:ab12"
		filed, moved     = "fb:post:777001", "fb:post:erased:ab12"
		realPost, other  = "fb:post:9001", "fb:account:333"
		otherPost        = "fb:post:8001"
		onFiled, waiting = "fb:comment:1", "fb:comment:2"
	)
	at := time.Now().UTC().Add(-2 * time.Hour)
	item := func(id, kind, source, author, thread string) *core.Item {
		it := &core.Item{ContentID: id, Platform: "facebook", Kind: kind, SourceID: source, AuthorID: author, AuthorKey: []byte(author),
			AuthorIsSource: author == source, ThreadID: thread, CreatedAt: at, ObservedAt: at, Text: "نص عن اسياسيل " + id,
			Status: core.StatusVisible, Version: 1}
		if kind != core.KindPost {
			it.ParentID = thread
		}
		return it
	}
	analyse := func(it *core.Item) {
		t.Helper()
		if st, err := s.WriteResults(ctx, []ItemResult{{Item: *it, Route: core.RouteComment, InputHash: it.InputHash(),
			Result: core.Result{Sentiment: "neutral", Entities: []core.Entity{{ID: "asiacell", Name: "Asiacell", Type: "brand", Sentiment: "neutral"}}},
			Prov:   core.Provenance{Provider: "p", Model: "m", AnalyzedAt: time.Now()}}}, RequestOutcome{}); err != nil || st.Written != 1 {
			t.Fatalf("%s: %+v %v", it.ContentID, st, err)
		}
	}
	post := item(filed, core.KindPost, subject, subject, filed)
	c1, c2 := item(onFiled, core.KindComment, subject, other, filed), item(waiting, core.KindComment, subject, other, filed)
	reply := item("fb:comment:3", core.KindReply, subject, other, filed)
	reply.ParentID = onFiled
	// Another page's comment on it, naming the account nowhere else.
	stray := item("fb:comment:4", core.KindComment, other, other, filed)
	kept := []*core.Item{item(realPost, core.KindPost, subject, subject, realPost), item(otherPost, core.KindPost, other, other, otherPost),
		item("fb:comment:5", core.KindComment, other, other, otherPost)}
	if _, err := s.Ingest(ctx, append([]*core.Item{post, c1, c2, reply, stray}, kept...), plan); err != nil {
		t.Fatal(err)
	}
	for _, it := range append([]*core.Item{post, c1, reply, stray}, kept...) {
		analyse(it)
	}
	// A photo of it, analysed, and one still to do; a held comment; its
	// comments' counts; the logs that name it.
	photo := core.MediaJob{MediaID: "fb:media:1", OwnerContentID: filed, Platform: "facebook", SourceID: subject, Kind: "image",
		Role: "content", Bucket: "b", Key: "1", AckFormat: core.AckContract}
	todo := photo
	todo.MediaID, todo.Key = "fb:media:2", "2"
	if _, err := s.InsertMediaJobs(ctx, []*core.MediaJob{&photo, &todo}, ContractConsumer); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishMedia(ctx, MediaResult{Job: photo, OwnerTime: at, Consumer: ContractConsumer, Result: core.MediaResult{Description: "صورة"},
		Prov: core.Provenance{Provider: "p", Model: "m", Route: core.RouteImage, AnalyzedAt: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	held := item("fb:comment:9", core.KindComment, other, other, filed)
	rec, _ := json.Marshal(held)
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO analysis.comment_holds (content_id, created_at, platform, post_id, source_id, author_key, observed_at, item)
			VALUES ($1, $2, 'facebook', $3, $4, $5, $2, $6)`, []any{held.ContentID, at, filed, other, []byte(other), rec}},
		{`INSERT INTO analysis.provider_requests (request_id, route, lane, provider, model, items, content_ids, status)
			VALUES (gen_random_uuid(), 'post', 'batch', 'p', 'm', 2, ARRAY[$1, $2], 'done')`, []any{realPost, filed}},
		{`INSERT INTO analysis.entity_candidates (norm, type, surface, examples) VALUES ('x', 'brand', 'X', ARRAY[$1, $2])`, []any{filed, realPost}},
		{`INSERT INTO analysis.embed_queue (content_id, created_at) VALUES ($1, now()) ON CONFLICT DO NOTHING`, []any{filed}},
		{`INSERT INTO analysis.past_readings (content_id, input_hash, source, source_version, route, lane, provider, model, prompt_version,
			taxonomy_version, schema_version, fallback, analyzed_at, result) VALUES ($1, 'h', 'archive', 1, 'post', 'batch', 'p', 'm', 'p5', 't', 's5',
			false, now(), '{}')`, []any{filed}},
		{`INSERT INTO analysis.full_read_set (key, kind, source_id) VALUES ($1, 'post', $2), ($2, 'account', $2)`, []any{filed, subject}},
		{`INSERT INTO analysis.full_read_waiting (content_id, source_id, post_id, created_at) VALUES ($1, $2, $3, now())`, []any{held.ContentID, subject, filed}},
		{`INSERT INTO analysis.full_read_from (key, since, search_id, searched_at) VALUES ($1, now(), 7, now()), ($2, now(), NULL, NULL)`, []any{filed, subject}},
		{`INSERT INTO analysis.full_read_gaps (post_id, until) VALUES ($1, now())`, []any{filed}},
		{`INSERT INTO analysis.model_trial_texts (run, content_id, created_at, place, route, request) VALUES ('t', $1, now(), 1, 'post', 1)`, []any{filed}},
		{`INSERT INTO analysis.model_trial_readings (run, way, pass, content_id, result) VALUES ('t', 'today', 1, $1, '{}')`, []any{filed}},
	} {
		if _, err := s.DB.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	count1 := core.CommentCounts{ContentID: onFiled, PostID: filed, Platform: "facebook", Score: 7, ObservedAt: at}
	if _, err := s.UpsertCommentCounts(ctx, []core.CommentCounts{count1}); err != nil {
		t.Fatal(err)
	}
	if n := rowsNaming(t, s, filed); len(n) < 12 {
		t.Fatalf("the test's rows name the post in only %v", n)
	}

	e := core.PersonalErasure{EventID: "ev1", RequestID: "req1", Subject: core.ErasureAccount, Platform: "fb", SubjectID: subject,
		ReplacementID: rep, OrderRef: "D-098/1"}
	stats, err := s.ErasePersonal(ctx, e, ContractConsumer)
	if err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.full_read_set WHERE key = $1 AND source_id = $2`, moved, rep); n != 1 ||
		count(t, s, `SELECT count(*) FROM analysis.full_read_set`) != 1 || count(t, s, `SELECT count(*) FROM analysis.full_read_waiting WHERE source_id = $1 AND post_id = $2`, rep, moved) != 1 ||
		count(t, s, `SELECT count(*) FROM analysis.full_read_from WHERE key = $1 AND search_id = 7 AND searched_at IS NOT NULL`, moved) != 1 || count(t, s, `SELECT count(*) FROM analysis.full_read_from`) != 1 ||
		count(t, s, `SELECT count(*) FROM analysis.full_read_gaps WHERE post_id = $1`, moved) != 1 {
		t.Fatal("the set read in full: want its post and comment under the replacement, and the account gone")
	}
	if stats["account_posts"] != 1 || stats["account_post_comments"] != 4 || stats["account_post_media"] != 2 {
		t.Fatalf("stats %v", stats)
	}
	clean := func(when string) {
		t.Helper()
		for _, id := range []string{filed, subject} {
			if n := rowsNaming(t, s, id); len(n) != 0 {
				t.Fatalf("%s: rows still name the account's number (%s): %v", when, id[:7], n)
			}
		}
	}
	clean("after the erasure")

	// The comments stay, on the moved post, with their analysis: the one it
	// was published from, and its copy under the next version.
	for id, parent := range map[string]string{onFiled: moved, waiting: moved, reply.ContentID: onFiled, stray.ContentID: moved} {
		if n := count(t, s, `SELECT count(*) FROM analysis.content_items WHERE content_id = $1 AND thread_id = $2 AND parent_id = $3 AND text <> ''`,
			id, moved, parent); n != 1 {
			t.Errorf("%s isn't kept on the moved post", id)
		}
	}
	for q, want := range map[string]int{
		`SELECT count(*) FROM analysis.analyses WHERE content_id IN ('fb:comment:1', 'fb:comment:3', 'fb:comment:4')`:                         6,
		`SELECT count(*) FROM analysis.analyses WHERE content_id IN ('fb:comment:1', 'fb:comment:3', 'fb:comment:4') AND is_current`:          3,
		`SELECT count(*) FROM analysis.analysis_queue WHERE content_id = 'fb:comment:2' AND thread_id = '` + moved + `'`:                      1,
		`SELECT count(*) FROM analysis.comment_holds WHERE post_id = '` + moved + `' AND item->>'ThreadID' = '` + moved + `'`:                 1,
		`SELECT count(*) FROM analysis.comment_ranks WHERE post_id = '` + moved + `' AND score = 7`:                                           1,
		`SELECT count(*) FROM analysis.comment_rank_todo WHERE post_id = '` + moved + `'`:                                                     1,
		`SELECT count(*) FROM analysis.media_jobs WHERE owner_content_id = '` + moved + `' AND source_id = '` + rep + `'`:                     2,
		`SELECT count(*) FROM analysis.media_analyses WHERE owner_content_id = '` + moved + `' AND source_id = '` + rep + `'`:                 1,
		`SELECT count(*) FROM analysis.provider_requests WHERE content_ids = ARRAY['` + realPost + `', '` + moved + `']`:                      1,
		`SELECT count(*) FROM analysis.entity_candidates WHERE examples = ARRAY['` + realPost + `']`:                                          1,
		`SELECT count(*) FROM analysis.content_items WHERE content_id = '` + realPost + `' AND source_id = '` + rep + `'`:                     1,
		`SELECT count(*) FROM analysis.content_items WHERE thread_id = '` + otherPost + `'`:                                                   2,
		`SELECT count(*) FROM analysis.analyses WHERE content_id IN ('` + otherPost + `', 'fb:comment:5') AND version = 1 AND is_current`:     2,
		`SELECT count(*) FROM analysis.content_index WHERE content_id IN ('` + realPost + `', '` + otherPost + `') AND state = 'analyzed'`:    2,
		`SELECT count(*) FROM analysis.rollup_dirty WHERE day = (SELECT day FROM analysis.entity_mentions WHERE content_id = 'fb:comment:1')`: 1,
	} {
		if n := count(t, s, q); n != want {
			t.Errorf("%s: %d, want %d", q, n, want)
		}
	}
	// Published again, naming the moved post.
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
	if res[filed] != nil {
		t.Error("the deleted post's result is still to be sent")
	}
	for _, id := range []string{onFiled, reply.ContentID, stray.ContentID} {
		if m := res[id]; m == nil || m.GetPostId() != moved || m.GetProvenance().GetAnalysisVersion() != 2 {
			t.Errorf("%s published again: %+v", id, m)
		}
	}
	media := outboxOf(t, s, topics.AnalysisMedia, func() *analysisv1.MediaAnalysis { return &analysisv1.MediaAnalysis{} })
	if len(media) != 1 || media[0].GetProvenance().GetAnalysisVersion() != 2 {
		t.Fatalf("media published again: %+v", media)
	}
	if err := conformance.MediaAnalysis(media[0], conformance.Options{}); err != nil {
		t.Error(err)
	}

	// A comment in flight during the erasure: its result is stored and
	// published under the replacements.
	analyse(c2)
	if m := results()[waiting]; m == nil || m.GetPostId() != moved || m.GetAccountId() != rep {
		t.Errorf("the result in flight: %+v", m)
	}
	clean("after a result in flight")

	// What arrives later under the old ID: the post isn't stored, the rest
	// goes to the moved one, as what fbs sends again does.
	again := *post
	again.SourceID, again.AuthorID, again.AuthorKey, again.Version = subject, subject, []byte(subject), 2
	late, resent := item("fb:comment:6", core.KindComment, subject, other, filed), item("fb:comment:7", core.KindComment, rep, other, moved)
	st, err := s.Ingest(ctx, []*core.Item{&again, late, resent}, plan)
	if err != nil || st.Suppressed != 1 || st.New != 2 {
		t.Fatalf("later items: %+v %v", st, err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.content_items WHERE content_id IN ('fb:comment:6', 'fb:comment:7') AND thread_id = $1`, moved); n != 2 {
		t.Errorf("%d later comments on the moved post, want 2", n)
	}
	count1.ContentID, count1.ObservedAt = "fb:comment:6", at.Add(time.Hour)
	if _, err := s.UpsertCommentCounts(ctx, []core.CommentCounts{count1}); err != nil {
		t.Fatal(err)
	}
	photo3 := photo
	photo3.MediaID, photo3.SourceID, photo3.OwnerContentID = "fb:media:3", subject, filed
	if _, err := s.InsertMediaJobs(ctx, []*core.MediaJob{&photo3}, ContractConsumer); err != nil {
		t.Fatal(err)
	}
	clean("after later records")

	// Applied again: nothing left to change.
	e.RequestID = "req2"
	if stats, err = s.ErasePersonal(ctx, e, ContractConsumer); err != nil || stats["account_posts"]+stats["account_post_comments"]+
		stats["account_post_media"]+stats["republished_results"]+stats["republished_media"] != 0 {
		t.Fatalf("again: %v %v", stats, err)
	}
}

// TestErasePersonalInFlight: an account is erased while its files' analysis,
// their faces and a post's vector are being worked out. What finishes
// afterwards takes the replacement; its own profile picture's analysis and
// faces aren't kept, and its crops wait to be deleted.
func TestErasePersonalInFlight(t *testing.T) {
	s := facesStore(t)
	if err := s.EnsureEmbeddings(context.Background(), 3, "test-model"); err != nil {
		t.Fatal(err)
	}
	s.ErasureKey = []byte(strings.Repeat("k", 32))
	s.ErasureMode = config.ErasureApply
	ctx := context.Background()
	const subject, rep = "fb:account:777003", "fb:account:erased:cd34"
	const filed, moved, realPost = "fb:post:777003", "fb:post:erased:cd34", "fb:post:9301"
	at := time.Now().UTC().Add(-2 * time.Hour)
	post := func(id string) *core.Item {
		return &core.Item{ContentID: id, Platform: "facebook", Kind: core.KindPost, SourceID: subject, AuthorID: subject, AuthorKey: []byte(subject),
			AuthorIsSource: true, ThreadID: id, CreatedAt: at, ObservedAt: at, Text: "نص " + id, Status: core.StatusVisible, Version: 1}
	}
	if _, err := s.Ingest(ctx, []*core.Item{post(filed), post(realPost)}, plan); err != nil {
		t.Fatal(err)
	}
	file := func(id, owner, role string) *core.MediaJob {
		return &core.MediaJob{MediaID: id, OwnerContentID: owner, Platform: "facebook", SourceID: subject, Kind: "image", Role: role,
			Bucket: "b", Key: id, AckFormat: core.AckContract}
	}
	if _, err := s.InsertMediaJobs(ctx, []*core.MediaJob{file("fb:media:41", subject, "profile_picture"), file("fb:media:42", realPost, "content"),
		file("fb:media:43", filed, "content")}, ContractConsumer); err != nil {
		t.Fatal(err)
	}
	// Claimed: the workers hold the old IDs from here on.
	jobs, err := s.ClaimMediaJobs(ctx, 10, time.Minute, false, 0, MediaOrder{})
	if err != nil || len(jobs) != 3 {
		t.Fatalf("claimed %d: %v", len(jobs), err)
	}
	e := core.PersonalErasure{EventID: "ev1", RequestID: "req1", Subject: core.ErasureAccount, Platform: "fb", SubjectID: subject,
		ReplacementID: rep, OrderRef: "D-098/1"}
	if _, err := s.ErasePersonal(ctx, e, ContractConsumer); err != nil {
		t.Fatal(err)
	}
	for i, j := range jobs {
		f, faces := testFaces(strings.Repeat(string("abc"[i]), 64), 1)
		if _, err := s.StoreFaces(ctx, f, faces, j); err != nil {
			t.Fatal(err)
		}
		// The same file seen before, under another media ID: only linked.
		if err := s.LinkFaceMedia(ctx, strings.Repeat(string("abc"[i]), 64), j); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishMedia(ctx, MediaResult{Job: j, OwnerTime: at, Consumer: ContractConsumer,
			Result: core.MediaResult{Description: "صورة", Logos: []core.Logo{{ID: "asiacell", Name: "Asiacell", Confidence: 0.9}}},
			Prov:   core.Provenance{Provider: "p", Model: "m", Route: core.RouteImage, AnalyzedAt: time.Now()}}); err != nil {
			t.Fatal(err)
		}
	}
	var es []Embedding
	for _, id := range []string{filed, realPost} {
		es = append(es, Embedding{Job: EmbedJob{ContentID: id, CreatedAt: at, Platform: "facebook", SourceID: subject, Kind: core.KindPost},
			Model: "test-model", Vector: []float32{1, 0, 0}})
	}
	if err := s.WriteEmbeddings(ctx, es); err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{subject, filed} {
		if n := rowsNaming(t, s, id); len(n) != 0 {
			t.Errorf("rows name the erased account's number (%s): %v", id[:7], n)
		}
	}
	for q, want := range map[string]int{
		`SELECT count(*) FROM analysis.media_analyses WHERE source_id = '` + rep + `' AND owner_content_id IN ('` + realPost + `', '` + moved + `')`: 2,
		`SELECT count(*) FROM analysis.face_media WHERE source_id = '` + rep + `' AND owner_content_id IN ('` + realPost + `', '` + moved + `')`:     2,
		`SELECT count(*) FROM analysis.embeddings WHERE content_id = '` + realPost + `' AND source_id = '` + rep + `'`:                               1,
		`SELECT count(*) FROM analysis.embeddings`: 1,
		`SELECT (SELECT count(*) FROM analysis.media_analyses WHERE media_id = 'fb:media:41')
			+ (SELECT count(*) FROM analysis.face_media WHERE media_id = 'fb:media:41')
			+ (SELECT count(*) FROM analysis.entity_mentions WHERE content_id = 'media:fb:media:41')
			+ (SELECT count(*) FROM analysis.outbox WHERE topic = '` + topics.AnalysisMedia + `' AND key = 'fb:media:41')`: 0,
		`SELECT count(*) FROM analysis.face_files`:                                                  2,
		`SELECT count(*) FROM analysis.face_crop_deletes`:                                           1,
		`SELECT count(*) FROM analysis.outbox WHERE topic = '` + topics.ContentMediaProcessed + `'`: 3,
	} {
		if n := count(t, s, q); n != want {
			t.Errorf("%s: %d, want %d", q, n, want)
		}
	}
	for _, m := range outboxOf(t, s, topics.AnalysisMedia, func() *analysisv1.MediaAnalysis { return &analysisv1.MediaAnalysis{} }) {
		if err := conformance.MediaAnalysis(m, conformance.Options{}); err != nil || m.GetAccountId() != rep {
			t.Errorf("published for %s: %v", m.GetAccountId(), err)
		}
	}
}
