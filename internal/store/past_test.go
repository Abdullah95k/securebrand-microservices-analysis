package store

import (
	"context"
	"testing"
	"time"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

var pastNow = PastToday{Prompt: "p5", Schema: "s5", Models: []string{"haiku", "strong"}}

// pastOf is a reading of November of an item's input as it is today.
func pastOf(it *core.Item, version int64, edit func(*PastReading)) PastReading {
	r := PastReading{ContentID: it.ContentID, InputHash: it.InputHash(), Version: version, Route: core.RouteComment,
		Prov: core.Provenance{Provider: "anthropic", Model: "haiku", PromptVersion: "p5", SchemaVersion: "s5", TaxonomyVersion: "t9", Lane: core.LaneBatch,
			AnalyzedAt: time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)},
		Result: core.Result{Lang: "ar", Sentiment: "negative", Score: -0.8, Confidence: 0.9, Topics: []string{"services.internet"},
			Entities: []core.Entity{{ID: "asiacell", Name: "اسياسيل", Type: "brand", Sentiment: "negative", Score: -0.8}}}}
	if edit != nil {
		edit(&r)
	}
	return r
}

func savePast(t *testing.T, s *Store, rs ...PastReading) int64 {
	t.Helper()
	n, err := s.SavePast(context.Background(), rs)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// takePast claims and writes the past readings of the items ids, as the
// pipeline does.
func takePast(t *testing.T, s *Store, ids ...string) WriteStats {
	t.Helper()
	ctx := context.Background()
	items, err := s.ClaimPast(ctx, ids, pastNow, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var rs []ItemResult
	for _, it := range items {
		r := it.Reading
		rs = append(rs, ItemResult{Item: it.Item, Route: r.Route, InputHash: r.InputHash, Result: r.Result, Prov: r.Prov,
			Taken: &Taken{From: PastArchive, QueueRoutes: it.QueueRoutes}})
	}
	st, err := s.WriteResults(ctx, rs, RequestOutcome{})
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// TestSavePast: one reading an item, the newest; a copy done again changes
// nothing, and one that an item took stays as it was taken.
func TestSavePast(t *testing.T) {
	s := testStore(t)
	it := comment("fb:comment:1", "شبكة اسياسيل خايسة", time.Now().Add(-time.Hour), "a1")
	model := func(m string) func(*PastReading) { return func(r *PastReading) { r.Prov.Model = m } }
	if n := savePast(t, s, pastOf(it, 2, model("second")), pastOf(it, 3, model("third")), pastOf(it, 1, model("first"))); n != 1 {
		t.Fatalf("%d saved, want 1", n)
	}
	have := func(want string, version int) {
		t.Helper()
		if n := count(t, s, `SELECT count(*) FROM analysis.past_readings WHERE model = $1 AND source_version = $2 AND source = 'archive'
			AND result->>'sentiment' = 'negative' AND taken_at IS NULL`, want, version); n != 1 {
			t.Fatalf("want %s of version %d", want, version)
		}
	}
	have("third", 3)
	if n := savePast(t, s, pastOf(it, 3, model("again")), pastOf(it, 2, model("older"))); n != 0 {
		t.Fatalf("%d saved again", n)
	}
	have("third", 3)
	if n := savePast(t, s, pastOf(it, 4, model("fourth"))); n != 1 {
		t.Fatal("a newer one is not kept")
	}
	have("fourth", 4)
	if _, err := s.DB.Exec(context.Background(), `UPDATE analysis.past_readings SET taken_at = now()`); err != nil {
		t.Fatal(err)
	}
	if n := savePast(t, s, pastOf(it, 5, nil)); n != 0 {
		t.Fatal("a taken one was replaced")
	}
	if n := savePast(t, s); n != 0 {
		t.Fatal("nothing to save")
	}
}

// TestTakePast: an item that waits for its first reading takes the past one
// of the same input: stored, marked, not published, not waiting any more.
// Everything else goes to the AI as before.
func TestTakePast(t *testing.T) {
	s := testStore(t)
	s.EmbedEnabled = true
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	items := map[string]*core.Item{}
	for _, id := range []string{"same", "strong", "changed", "model", "prompt", "schema", "none", "asked", "leased", "read"} {
		it := comment("fb:comment:"+id, "نص "+id, at, "a"+id)
		it.Version = 7 // read through the contract: a reading of it would be published
		items[id] = it
	}
	post := &core.Item{ContentID: "fb:post:same", Platform: "facebook", Kind: core.KindPost, SourceID: "fb:page:1", CreatedAt: at, ObservedAt: at,
		Text: "منشور", Status: core.StatusVisible, Version: 7}
	all := []*core.Item{post}
	ids := []string{post.ContentID}
	for _, it := range items {
		all, ids = append(all, it), append(ids, it.ContentID)
	}
	if _, err := s.Ingest(ctx, all, plan); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.DB.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`UPDATE analysis.analysis_queue SET request_id = gen_random_uuid() WHERE content_id = 'fb:comment:asked'`)
	exec(`UPDATE analysis.analysis_queue SET lease_until = now() + interval '1 minute' WHERE content_id = 'fb:comment:leased'`)
	exec(`UPDATE analysis.content_index SET analyzed_hash = text_hash, analyzed_route = 'comment' WHERE content_id = 'fb:comment:read'`)
	savePast(t, s, pastOf(post, 1, nil), pastOf(items["same"], 1, nil),
		pastOf(items["strong"], 2, func(r *PastReading) { r.Route, r.Prov.Model = core.RouteEscalation, "strong" }),
		pastOf(items["changed"], 1, func(r *PastReading) { r.InputHash = items["same"].InputHash() }),
		pastOf(items["model"], 1, func(r *PastReading) { r.Prov.Model = "old" }),
		pastOf(items["prompt"], 1, func(r *PastReading) { r.Prov.PromptVersion = "p4" }),
		pastOf(items["schema"], 1, func(r *PastReading) { r.Prov.SchemaVersion = "s4" }),
		pastOf(items["asked"], 1, nil), pastOf(items["leased"], 1, nil), pastOf(items["read"], 1, nil))

	counted := func(wantPosts, wantComments PastCount) {
		t.Helper()
		posts, comments, err := s.CountPast(ctx, ids, pastNow)
		if err != nil || posts != wantPosts || comments != wantComments {
			t.Fatalf("posts %+v comments %+v %v, want %+v and %+v", posts, comments, err, wantPosts, wantComments)
		}
	}
	counted(PastCount{Same: 1}, PastCount{Same: 2, Changed: 1, Other: 3, None: 1})
	if st := takePast(t, s, ids...); st.Written != 3 || st.Stale != 0 || st.Duplicate != 0 {
		t.Fatalf("%+v, want 3 taken", st)
	}
	counted(PastCount{}, PastCount{Changed: 1, Other: 3, None: 1})
	if st := takePast(t, s, ids...); st.Written != 0 {
		t.Fatalf("taken twice: %+v", st)
	}

	// The reading is November's, and says so; its version is of today.
	var model, route, sentiment, from string
	var analyzed, taken time.Time
	var version, cost int
	if err := s.DB.QueryRow(ctx, `SELECT model, route, sentiment, taken_from, analyzed_at, taken_at, version, cost_usd::int FROM analysis.analyses
		WHERE content_id = 'fb:comment:strong' AND is_current`).Scan(&model, &route, &sentiment, &from, &analyzed, &taken, &version, &cost); err != nil {
		t.Fatal(err)
	}
	if model != "strong" || route != core.RouteEscalation || sentiment != "negative" || from != PastArchive || cost != 0 ||
		!analyzed.Equal(time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)) || time.Since(taken) > time.Minute || int64(version) < time.Now().Unix()/60-5 {
		t.Errorf("%s %s %s from %s at %v, taken %v, version %d, cost %d", model, route, sentiment, from, analyzed, taken, version, cost)
	}
	for q, want := range map[string]int{
		`SELECT count(*) FROM analysis.analyses`: 3,
		`SELECT count(*) FROM analysis.outbox`:   0,
		`SELECT count(*) FROM analysis.entity_mentions WHERE entity_id = 'asiacell' AND confidence IS NULL`:                         3,
		`SELECT count(*) FROM analysis.past_readings WHERE taken_at IS NOT NULL`:                                                    3,
		`SELECT count(*) FROM analysis.content_index WHERE state = 'analyzed' AND content_id LIKE '%same'`:                          2,
		`SELECT count(*) FROM analysis.analysis_queue`:                                                                              8,
		`SELECT count(*) FROM analysis.analysis_queue WHERE content_id IN ('fb:post:same', 'fb:comment:same', 'fb:comment:strong')`: 0,
		`SELECT count(*) FROM analysis.analysis_queue WHERE lease_until > now() AND content_id <> 'fb:comment:leased'`:              0,
		`SELECT count(*) FROM analysis.embed_queue WHERE content_id IN ('fb:post:same', 'fb:comment:same', 'fb:comment:strong')`:    3,
	} {
		if n := count(t, s, q); n != want {
			t.Errorf("%s: %d, want %d", q, n, want)
		}
	}
	totals, bytes, err := s.PastReport(ctx)
	if err != nil || bytes == 0 || len(totals) != 2 || totals[0] != (PastTotals{Platform: "fb", Kind: "comment", Readings: 9, Taken: 2}) ||
		totals[1] != (PastTotals{Platform: "fb", Kind: "post", Readings: 1, Taken: 1}) {
		t.Errorf("report %+v, %d bytes, %v", totals, bytes, err)
	}

	// Undone: found by its mark, read by the AI once more with the same model
	// and questions, also over a stronger model's, and published.
	f := ReanalyzeFilter{Taken: true}
	again, err := s.SelectForReanalysis(ctx, f)
	if err != nil || len(again) != 3 {
		t.Fatalf("%d to read again, want the 3 taken: %v", len(again), err)
	}
	for _, id := range []string{"same", "strong"} {
		it := items[id]
		ws, err := s.WriteResults(ctx, []ItemResult{{Item: *it, Route: core.RouteComment, InputHash: it.InputHash(), Result: core.Result{Sentiment: "neutral"},
			Prov: core.Provenance{Provider: "anthropic", Model: "haiku", PromptVersion: "p5", SchemaVersion: "s5", TaxonomyVersion: "t9", AnalyzedAt: time.Now()}}},
			RequestOutcome{})
		if err != nil || ws.Written != 1 {
			t.Fatalf("%s read again: %+v %v", id, ws, err)
		}
	}
	if out := outboxOf(t, s, topics.AnalysisResult, func() *analysisv1.ItemAnalysis { return &analysisv1.ItemAnalysis{} }); len(out) != 2 {
		t.Errorf("%d published, want the 2 read again", len(out))
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.analyses WHERE is_current AND taken_at IS NOT NULL`); n != 1 {
		t.Errorf("%d taken ones current, want the post's", n)
	}
	// Two at the same moment: the AI's stays, whoever comes second.
	if ws := func() WriteStats {
		it := items["same"]
		ws, err := s.WriteResults(ctx, []ItemResult{{Item: *it, Route: core.RouteComment, InputHash: it.InputHash(), Result: core.Result{Sentiment: "mixed"},
			Prov: core.Provenance{Model: "haiku"}, Taken: &Taken{From: PastArchive, QueueRoutes: []string{core.RouteComment}}}}, RequestOutcome{})
		if err != nil {
			t.Fatal(err)
		}
		return ws
	}(); ws.Duplicate != 1 {
		t.Errorf("a past reading over the AI's: %+v", ws)
	}
}

// TestWaitingIDs walks through the queue's text routes.
func TestWaitingIDs(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour)
	if _, err := s.Ingest(ctx, []*core.Item{comment("fb:comment:3", "ج", at, "a"), comment("fb:comment:1", "ا", at, "a"), comment("fb:comment:2", "ب", at, "a")}, plan); err != nil {
		t.Fatal(err)
	}
	var got []string
	for after := ""; ; {
		ids, err := s.WaitingIDs(ctx, after, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(ids) == 0 {
			break
		}
		got, after = append(got, ids...), ids[len(ids)-1]
	}
	if len(got) != 3 || got[0] != "fb:comment:1" || got[2] != "fb:comment:3" {
		t.Errorf("%v", got)
	}
}

// TestTakePastEditedMeanwhile: an item edited between the claim and the
// write, or read by the AI and queued again on purpose, keeps its place in
// the queue: its new text is read by the AI.
func TestTakePastEditedMeanwhile(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	edited, asked := comment("fb:comment:1", "قبل", at, "a1"), comment("fb:comment:2", "نص", at, "a2")
	if _, err := s.Ingest(ctx, []*core.Item{edited, asked}, plan); err != nil {
		t.Fatal(err)
	}
	savePast(t, s, pastOf(edited, 1, nil), pastOf(asked, 1, nil))
	items, err := s.ClaimPast(ctx, []string{edited.ContentID, asked.ContentID}, pastNow, time.Minute)
	if err != nil || len(items) != 2 {
		t.Fatalf("%d claimed: %v", len(items), err)
	}
	now := *edited
	now.Text, now.ObservedAt = "بعد", at.Add(time.Minute)
	if st, err := s.Ingest(ctx, []*core.Item{&now}, plan); err != nil || st.Edited != 1 {
		t.Fatalf("%+v %v", st, err)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.content_index SET analyzed_hash = text_hash, analyzed_route = 'comment' WHERE content_id = $1`, asked.ContentID); err != nil {
		t.Fatal(err)
	}
	var rs []ItemResult
	for _, it := range items {
		rs = append(rs, ItemResult{Item: it.Item, Route: it.Reading.Route, InputHash: it.Reading.InputHash, Result: it.Reading.Result, Prov: it.Reading.Prov,
			Taken: &Taken{From: PastArchive, QueueRoutes: it.QueueRoutes}})
	}
	st, err := s.WriteResults(ctx, rs, RequestOutcome{})
	if err != nil || st.Written != 0 || st.Stale != 1 || st.Duplicate != 1 {
		t.Fatalf("%+v %v, want one stale and one duplicate", st, err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.analysis_queue`); n != 2 {
		t.Errorf("%d still queued, want both", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.past_readings WHERE taken_at IS NOT NULL`); n != 0 {
		t.Errorf("%d marked as taken", n)
	}
}
