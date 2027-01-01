package store

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

func plan(it *core.Item) Plan {
	return Plan{Route: core.RouteComment, Lane: core.LaneBatch, Priority: core.PriorityNormal}
}

func comment(id, text string, at time.Time, author string) *core.Item {
	return &core.Item{ContentID: id, Platform: "facebook", Kind: core.KindComment, SourceID: "fb:page:1", ThreadID: "fb:post:1",
		ParentID: "fb:post:1", AuthorKey: []byte(author), CreatedAt: at, ObservedAt: at, Text: text, Status: core.StatusVisible}
}

func count(t *testing.T, s *Store, q string, args ...any) int {
	t.Helper()
	var n int
	if err := s.DB.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

func TestIngestIdempotentEditsDeletionsSkips(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Date(2026, 10, 30, 21, 30, 0, 0, time.UTC) // 2026-10-31 00:30 in Baghdad
	items := []*core.Item{
		comment("fb:comment:1", "شبكة اسياسيل خايسة", at, "a1"),
		comment("fb:comment:2", "", at, "a2"), // nothing to analyse
		{ContentID: "fb:post:1", Platform: "facebook", Kind: core.KindPost, SourceID: "fb:page:1", SourceName: "Asiacell",
			CreatedAt: at.Add(-time.Hour), ObservedAt: at, Text: "عرض جديد", Status: core.StatusVisible},
	}
	st, err := s.Ingest(ctx, items, plan)
	if err != nil {
		t.Fatal(err)
	}
	if st.New != 3 || st.Skipped != 1 {
		t.Fatalf("first ingest: %+v", st)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.analysis_queue`); n != 2 {
		t.Fatalf("queued %d, want 2", n)
	}
	// Same content again (a re-scrape): nothing changes.
	st, err = s.Ingest(ctx, []*core.Item{comment("fb:comment:1", "شبكة اسياسيل خايسة", at, "a1")}, plan)
	if err != nil || st.Unchanged != 1 {
		t.Fatalf("re-scrape: %+v %v", st, err)
	}
	// An edit updates the text and re-queues.
	if _, err := s.DB.Exec(ctx, `DELETE FROM analysis.analysis_queue`); err != nil {
		t.Fatal(err)
	}
	st, err = s.Ingest(ctx, []*core.Item{comment("fb:comment:1", "شبكة اسياسيل تمام", at, "a1")}, plan)
	if err != nil || st.Edited != 1 {
		t.Fatalf("edit: %+v %v", st, err)
	}
	if n := count(t, s, `SELECT edit_count FROM analysis.content_items WHERE content_id = 'fb:comment:1'`); n != 1 {
		t.Fatalf("edit_count %d", n)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.analysis_queue WHERE reason = 'edit'`); n != 1 {
		t.Fatal("edit not queued")
	}
	// A deletion keeps the text; a later sighting restores it.
	del := comment("fb:comment:1", "", at, "a1")
	del.Status = core.StatusDeleted
	if st, err = s.Ingest(ctx, []*core.Item{del}, plan); err != nil || st.Deleted != 1 {
		t.Fatalf("delete: %+v %v", st, err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.content_items WHERE status = 'deleted' AND text IS NOT NULL`); n != 1 {
		t.Fatal("deleted item lost its text")
	}
	if _, err = s.Ingest(ctx, []*core.Item{comment("fb:comment:1", "شبكة اسياسيل تمام", at, "a1")}, plan); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.content_items WHERE status = 'visible' AND content_id = 'fb:comment:1'`); n != 1 {
		t.Fatal("not visible again")
	}
}

func TestClaimWriteResultsAndStaleness(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	c1 := comment("fb:comment:1", "حلو", at, "a1")
	c1.Version = 1 // a contract item: its result is published
	if _, err := s.Ingest(ctx, []*core.Item{c1, comment("fb:comment:2", "زين", at, "a2")}, plan); err != nil {
		t.Fatal(err)
	}
	claimed, err := s.Claim(ctx, core.LaneBatch, core.RouteComment, 10, time.Hour, 0)
	if err != nil || len(claimed) != 2 {
		t.Fatalf("claim: %d %v", len(claimed), err)
	}
	if again, _ := s.Claim(ctx, core.LaneBatch, core.RouteComment, 10, time.Hour, 0); len(again) != 0 {
		t.Fatal("leased items claimed twice")
	}
	req := uuid.New()
	var cids []string
	var hashes [][]byte
	for _, c := range claimed {
		cids, hashes = append(cids, c.Item.ContentID), append(hashes, c.Item.InputHash())
	}
	if err := s.StartRequest(ctx, RequestRow{ID: req, Route: core.RouteComment, Lane: core.LaneBatch, Provider: "fake", Model: "m",
		ContentIDs: cids, InputHashes: hashes, EstCostUSD: 0.01}); err != nil {
		t.Fatal(err)
	}
	// Item 2 is edited while the request is in flight: its result is stale.
	if _, err := s.Ingest(ctx, []*core.Item{comment("fb:comment:2", "زين جدا", at, "a2")}, plan); err != nil {
		t.Fatal(err)
	}
	var results []ItemResult
	for i, c := range claimed {
		results = append(results, ItemResult{Item: c.Item, Route: core.RouteComment, InputHash: hashes[i],
			Result: core.Result{Sentiment: "positive", Lang: "ar", Topics: []string{"telecom.network"},
				Entities: []core.Entity{{ID: "asiacell", Name: "Asiacell", Type: "brand", Sentiment: "positive", Aspect: "network"}}},
			Prov: core.Provenance{Provider: "fake", Model: "m", PromptVersion: "p1", TaxonomyVersion: "t", SchemaVersion: "s1",
				Lane: core.LaneBatch, AnalyzedAt: time.Now()}})
	}
	ws, err := s.WriteResults(ctx, results, RequestOutcome{ID: req, CostUSD: 0.002, Usage: [4]int{100, 50, 0, 0}})
	if err != nil {
		t.Fatal(err)
	}
	if ws.Written != 1 || ws.Stale != 1 {
		t.Fatalf("write stats %+v", ws)
	}
	// The edited item stays queued (its new text needs analysis).
	if n := count(t, s, `SELECT count(*) FROM analysis.analysis_queue WHERE content_id = 'fb:comment:2'`); n != 1 {
		t.Fatal("edited item lost its queue entry")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.analysis_queue WHERE content_id = 'fb:comment:1'`); n != 0 {
		t.Fatal("analysed item still queued")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.entity_mentions WHERE entity_id = 'asiacell'`); n != 1 {
		t.Fatal("mention not stored")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.outbox`); n != 1 {
		t.Fatal("no outbox record")
	}
	// Writing the same result again (a re-polled batch) is a duplicate.
	ws, err = s.WriteResults(ctx, results[:1], RequestOutcome{})
	if err != nil || ws.Duplicate != 1 {
		t.Fatalf("duplicate: %+v %v", ws, err)
	}
	// Spend is recorded for the budget.
	spent, err := s.SpentSince(ctx, time.Now().Add(-time.Hour), "")
	if err != nil || spent < 0.0019 || spent > 0.0021 {
		t.Fatalf("spent %v %v", spent, err)
	}
	// Rollups of the dirty day.
	if n, err := s.RecomputeDirtyDays(ctx, 10, 0); err != nil || n != 1 {
		t.Fatalf("rollups: %d %v", n, err)
	}
	if n := count(t, s, `SELECT mentions FROM analysis.rollup_entity_daily WHERE entity_id = 'asiacell'`); n != 1 {
		t.Fatal("entity rollup")
	}
	if n := count(t, s, `SELECT mentions FROM analysis.rollup_entity_topic_daily WHERE entity_id = 'asiacell' AND topic = 'telecom.network'`); n != 1 {
		t.Fatal("entity topic rollup")
	}
	if n := count(t, s, `SELECT positive FROM analysis.rollup_source_daily WHERE source_id = 'fb:page:1'`); n != 1 {
		t.Fatal("source rollup")
	}
}

func TestFailuresBackoffAndDeadLetters(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour)
	if _, err := s.Ingest(ctx, []*core.Item{comment("fb:comment:9", "ليش؟", at, "a9")}, plan); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 3; attempt++ {
		if _, err := s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET not_before = now() - interval '1s'`); err != nil {
			t.Fatal(err)
		}
		c, err := s.Claim(ctx, core.LaneBatch, core.RouteComment, 10, time.Hour, 0)
		if err != nil || len(c) != 1 || c[0].Attempts != attempt {
			t.Fatalf("attempt %d: %+v %v", attempt, c, err)
		}
		id := uuid.New()
		if err := s.StartRequest(ctx, RequestRow{ID: id, Route: core.RouteComment, Lane: core.LaneBatch, Provider: "p", Model: "m",
			ContentIDs: []string{"fb:comment:9"}, InputHashes: [][]byte{{}}}); err != nil {
			t.Fatal(err)
		}
		if err := s.FailRequest(ctx, id, "boom", 3); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.dead_letters WHERE content_id = 'fb:comment:9'`); n != 1 {
		t.Fatal("not dead-lettered after max attempts")
	}
	hour := time.Now().Add(-time.Hour)
	for _, c := range []struct {
		f    DeadFilter
		want int64
	}{
		{DeadFilter{}, 1}, {DeadFilter{Route: core.RouteComment, Reason: "oo", FailedSince: hour}, 1}, {DeadFilter{Route: core.RoutePost}, 0},
		{DeadFilter{Reason: "credit"}, 0}, {DeadFilter{FailedSince: time.Now().Add(time.Hour)}, 0},
	} {
		if n, err := s.CountFailed(ctx, c.f); err != nil || n != c.want {
			t.Errorf("%+v: %d %v, want %d", c.f, n, err, c.want)
		}
		if c.want > 0 {
			continue
		}
		if n, err := s.ReplayFailed(ctx, c.f, 10); err != nil || n != 0 {
			t.Errorf("%+v replayed: %d %v", c.f, n, err)
		}
	}
	if n, err := s.ReplayFailed(ctx, DeadFilter{Reason: "boom", FailedSince: hour}, 10); err != nil || n != 1 {
		t.Fatalf("replay: %d %v", n, err)
	}
	// An unsent claim (budget) does not count an attempt.
	c, _ := s.Claim(ctx, core.LaneBatch, core.RouteComment, 10, time.Hour, 0)
	if len(c) != 1 {
		t.Fatal("replayed item not claimable")
	}
	if err := s.ReleaseUnsent(ctx, []string{"fb:comment:9"}, core.RouteComment, 0); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT attempts FROM analysis.analysis_queue WHERE content_id = 'fb:comment:9'`); n != 0 {
		t.Fatalf("attempts after release = %d", n)
	}
}

// TestFbErasureOnlyRecorded: owner D-098. fb.erasure.v1 requests are
// recorded, never applied, in apply mode too.
func TestFbErasureOnlyRecorded(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-2 * time.Hour)
	a := comment("fb:comment:1", "اسياسيل زين", at, "author-x")
	b := comment("fb:comment:2", "اسياسيل سيء", at, "author-y")
	a.Accounts = []core.Account{{ID: "author-x", Platform: "facebook", Handle: "x"}, {ID: "fb:page:1", Platform: "facebook", DisplayName: "Page 1"}}
	b.Accounts = []core.Account{{ID: "author-y", Platform: "facebook", Handle: "y"}}
	a.AuthorID, b.AuthorID = "author-x", "author-y"
	if _, err := s.Ingest(ctx, []*core.Item{a, b}, plan); err != nil {
		t.Fatal(err)
	}
	for _, it := range []*core.Item{a, b} {
		if _, err := s.WriteResults(ctx, []ItemResult{{Item: *it, Route: core.RouteComment, InputHash: it.InputHash(),
			Result: core.Result{Sentiment: "neutral", Entities: []core.Entity{{ID: "asiacell", Name: "Asiacell", Type: "brand", Sentiment: "neutral"}}},
			Prov:   core.Provenance{Provider: "p", Model: "m", AnalyzedAt: time.Now()}}}, RequestOutcome{}); err != nil {
			t.Fatal(err)
		}
	}
	// Recorded only: the author's and the page's items, results and names
	// stay, and the author's later comment is kept.
	for _, e := range []core.Erasure{{RequestID: "r1", Subject: "author", AuthorKey: []byte("author-x")},
		{RequestID: "r2", Subject: "source", SourceID: "fb:page:1"}} {
		stats, err := s.Erase(ctx, e, "analysis")
		if err != nil || stats["recorded"] != 1 {
			t.Fatalf("%s: %v %v", e.RequestID, stats, err)
		}
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.content_items WHERE text IS NOT NULL AND author_key IS NOT NULL AND status = 'visible'`); n != 2 {
		t.Fatal("an fb.erasure.v1 request redacted items")
	}
	for tbl, want := range map[string]int{"analyses": 2, "entity_mentions": 2, "accounts": 3} {
		if n := count(t, s, `SELECT count(*) FROM analysis.`+tbl); n != want {
			t.Fatalf("%s: %d rows, want %d", tbl, n, want)
		}
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.erasures WHERE mode = 'record' AND done_at IS NULL`); n != 2 {
		t.Fatal("requests not recorded")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.erased_subjects`); n != 0 {
		t.Fatal("an fb.erasure.v1 request suppresses the subject")
	}
	st, err := s.Ingest(ctx, []*core.Item{comment("fb:comment:3", "نص جديد", at, "author-x")}, plan)
	if err != nil || st.Suppressed != 0 || st.New != 1 {
		t.Fatalf("later comment: %+v %v", st, err)
	}
	// A subject erased before D-098 stays suppressed.
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.erased_subjects (subject_type, subject_key) VALUES ('author', $1)`,
		hex.EncodeToString([]byte("author-old"))); err != nil {
		t.Fatal(err)
	}
	st, err = s.Ingest(ctx, []*core.Item{comment("fb:comment:4", "نص اخر", at, "author-old")}, plan)
	if err != nil || st.Suppressed != 1 {
		t.Fatalf("suppression: %+v %v", st, err)
	}
}

func TestRegistryAndCandidates(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	seed, err := entities.LoadSeed("")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := s.SeedIfEmpty(ctx, seed); err != nil || !ok {
		t.Fatalf("seed: %v %v", ok, err)
	}
	if ok, _ := s.SeedIfEmpty(ctx, seed); ok {
		t.Fatal("seeded twice")
	}
	reg, err := s.LoadRegistry(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if m := reg.Find("والله شبكة آسيا سيل اليوم واقفة"); len(m) != 1 || m[0].EntityID != "asiacell" || m[0].Tracked {
		t.Fatalf("find: %+v", m)
	}
	if err := s.AddCandidates(ctx, []Candidate{{Surface: "شركة نجمة", Type: "brand", ContentID: "c1"},
		{Surface: "شركة نجمة", Type: "brand", ContentID: "c2"}, {Surface: "Ali", Type: "person_private", ContentID: "c3"}}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.PendingCandidates(ctx, 2, 10)
	if err != nil || len(rows) != 1 || rows[0].Seen != 2 {
		t.Fatalf("candidates %+v %v", rows, err)
	}
	if err := s.ResolveCandidate(ctx, rows[0].Norm, "brand", "accept", "najma", "Najma"); err != nil {
		t.Fatal(err)
	}
	// A second decision (the curator after a person) would duplicate it.
	if err := s.DecideCandidate(ctx, rows[0].Norm, "brand", EntityDecision{Action: "approve", ID: "najma", Name: "Najma", By: "model"}); err == nil {
		t.Fatal("a decided candidate was decided again")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.entities WHERE entity_id LIKE 'najma%'`); n != 1 {
		t.Fatalf("%d najma entities, want 1", n)
	}
	if err := s.TrackEntity(ctx, "c1", "asiacell", "own"); err == nil {
		t.Fatal("tracking for an unknown client should fail")
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.clients (client_id, name) VALUES ('c1', 'Client')`); err != nil {
		t.Fatal(err)
	}
	if err := s.TrackEntity(ctx, "c1", "asiacell", "own"); err != nil {
		t.Fatal(err)
	}
	reg, _ = s.LoadRegistry(ctx)
	if e, ok := reg.Get("asiacell"); !ok || !e.Tracked {
		t.Fatal("tracked flag")
	}
	if e, ok := reg.Get("najma"); !ok || e.Name != "Najma" {
		t.Fatal("accepted candidate missing")
	}
	if err := s.MergeEntity(ctx, "najma", "asiacell"); err != nil {
		t.Fatal(err)
	}
	reg, _ = s.LoadRegistry(ctx)
	if e, ok := reg.Get("najma"); !ok || e.ID != "asiacell" {
		t.Fatal("merge not followed")
	}
	if !bytes.Equal([]byte(reg.Link("", "شركة نجمة")), []byte("asiacell")) {
		t.Fatalf("alias moved: %q", reg.Link("", "شركة نجمة"))
	}
}

func TestReanalysisAndEscalationVersions(t *testing.T) {
	s := testStore(t)
	testenv.VersionsFromOne(t, s.DB)
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour)
	it := comment("fb:comment:5", "اسياسيل", at, "a5")
	if _, err := s.Ingest(ctx, []*core.Item{it}, plan); err != nil {
		t.Fatal(err)
	}
	write := func(route, model string) WriteStats {
		t.Helper()
		ws, err := s.WriteResults(ctx, []ItemResult{{Item: *it, Route: route, InputHash: it.InputHash(), Result: core.Result{Sentiment: "neutral"},
			Prov: core.Provenance{Provider: "p", Model: model, PromptVersion: "p1", TaxonomyVersion: "t1", AnalyzedAt: time.Now()}}}, RequestOutcome{})
		if err != nil {
			t.Fatal(err)
		}
		return ws
	}
	if ws := write(core.RouteComment, "m1"); ws.Written != 1 {
		t.Fatal("first analysis")
	}
	if ws := write(core.RouteComment, "m1"); ws.Duplicate != 1 {
		t.Fatal("a re-polled result must be a duplicate")
	}
	// A model switch (re-analysis on the same route) writes a new version.
	if ws := write(core.RouteComment, "m2"); ws.Written != 1 {
		t.Fatalf("re-analysis with another model dropped: %+v", ws)
	}
	if ws := write(core.RouteEscalation, "strong"); ws.Written != 1 {
		t.Fatal("escalation")
	}
	// A late primary result never replaces the escalated one.
	if ws := write(core.RouteComment, "m3"); ws.Duplicate != 1 {
		t.Fatalf("late comment result replaced the escalation: %+v", ws)
	}
	var model string
	var version int
	if err := s.DB.QueryRow(ctx, `SELECT model, version FROM analysis.analyses WHERE content_id = $1 AND is_current`, it.ContentID).Scan(&model, &version); err != nil {
		t.Fatal(err)
	}
	if model != "strong" || version != 3 {
		t.Fatalf("current = %s v%d, want strong v3", model, version)
	}
}

// TestVersionsStartFromTheTime: the first version of an item or a file is
// the time in minutes, so it is above any version an earlier database gave
// it, and each further analysis adds one. After a restore from a backup
// the next one starts from the time again.
func TestVersionsStartFromTheTime(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour)
	it := comment("fb:comment:6", "اسياسيل", at, "a6")
	it.Version = 1 // read through the contract, so it is published
	started := int(time.Now().Unix() / 60)
	if _, err := s.Ingest(ctx, []*core.Item{it}, plan); err != nil {
		t.Fatal(err)
	}
	job := &core.MediaJob{MediaID: "fb:media:6", OwnerContentID: it.ContentID, Platform: "facebook", SourceID: "fb:account:1",
		Kind: "comment_photo", Bucket: "b", Key: "k", AckFormat: core.AckContract}
	if _, err := s.InsertMediaJobs(ctx, []*core.MediaJob{job}, ContractConsumer); err != nil {
		t.Fatal(err)
	}
	analyse := func(model string) {
		t.Helper()
		p := core.Provenance{Provider: "p", Model: model, PromptVersion: "p1", TaxonomyVersion: "t1", AnalyzedAt: time.Now()}
		if ws, err := s.WriteResults(ctx, []ItemResult{{Item: *it, Route: core.RouteComment, InputHash: it.InputHash(),
			Result: core.Result{Sentiment: "neutral"}, Prov: p}}, RequestOutcome{}); err != nil || ws.Written != 1 {
			t.Fatalf("%s: %+v %v", model, ws, err)
		}
		if err := s.FinishMedia(ctx, MediaResult{Job: *job, OwnerTime: at, Consumer: ContractConsumer, Prov: p}); err != nil {
			t.Fatal(err)
		}
	}
	analyse("m1")
	analyse("m2")
	ended := int(time.Now().Unix() / 60)
	items := outboxOf(t, s, topics.AnalysisResult, func() *analysisv1.ItemAnalysis { return &analysisv1.ItemAnalysis{} })
	media := outboxOf(t, s, topics.AnalysisMedia, func() *analysisv1.MediaAnalysis { return &analysisv1.MediaAnalysis{} })
	if len(items) != 2 || len(media) != 2 {
		t.Fatalf("%d results and %d media results published, want 2 and 2", len(items), len(media))
	}
	// An item's row counts before its first analysis, a file's from it.
	first, file := int(items[0].GetProvenance().GetAnalysisVersion()), int(media[0].GetProvenance().GetAnalysisVersion())
	if first <= started || first > ended+1 || file < started || file > ended {
		t.Errorf("first versions %d and %d, want the time in minutes (%d to %d)", first, file, started, ended)
	}
	for i := range 2 {
		if v, id := items[i].GetProvenance().GetAnalysisVersion(), items[i].GetEventId(); int(v) != first+i || id != fmt.Sprintf("fb:comment:6:%d", v) {
			t.Errorf("analysis %d of the comment: version %d, event %s, after a first version %d", i+1, v, id, first)
		}
		if v, id := media[i].GetProvenance().GetAnalysisVersion(), media[i].GetEventId(); int(v) != file+i || id != fmt.Sprintf("fb:media:6:%d", v) {
			t.Errorf("analysis %d of the photo: version %d, event %s, after a first version %d", i+1, v, id, file)
		}
	}

	// After a restore from a backup the counters are behind what was sent.
	for _, q := range []string{`UPDATE analysis.content_index SET analysis_version = 3`, `UPDATE analysis.media_analyses SET version = 3`,
		`DELETE FROM analysis.analyses`, `DELETE FROM analysis.outbox`} {
		if _, err := s.DB.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	analyse("m3")
	items = outboxOf(t, s, topics.AnalysisResult, func() *analysisv1.ItemAnalysis { return &analysisv1.ItemAnalysis{} })
	media = outboxOf(t, s, topics.AnalysisMedia, func() *analysisv1.MediaAnalysis { return &analysisv1.MediaAnalysis{} })
	if len(items) != 1 || len(media) != 1 || int(items[0].GetProvenance().GetAnalysisVersion()) < started ||
		int(media[0].GetProvenance().GetAnalysisVersion()) < started {
		t.Errorf("after a restore: %v %v, want versions from the time (%d)", items, media, started)
	}
}

// TestMediaMentionsReanalysed: a media file analysed again replaces its
// mentions.
func TestMediaMentionsReanalysed(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour)
	it := comment("fb:comment:7", "صورة", at, "author-z")
	if _, err := s.Ingest(ctx, []*core.Item{it}, plan); err != nil {
		t.Fatal(err)
	}
	job := core.MediaJob{MediaID: "m7", OwnerContentID: it.ContentID, Platform: "facebook", SourceID: "fb:page:1", Kind: "comment_photo",
		Bucket: "b", Key: "k", AckFormat: "fb"}
	if _, err := s.InsertMediaJobs(ctx, []*core.MediaJob{&job}, "analysis"); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishMedia(ctx, MediaResult{Job: job, OwnerTime: at, Consumer: "analysis",
		Result: core.MediaResult{Sentiment: "neutral", Logos: []core.Logo{{ID: "asiacell", Name: "Asiacell", Confidence: 0.9}}},
		Prov:   core.Provenance{Provider: "p", Model: "m", AnalyzedAt: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	// Re-analysis under another owner time replaces, never duplicates.
	if err := s.FinishMedia(ctx, MediaResult{Job: job, OwnerTime: at.Add(time.Hour), Consumer: "analysis",
		Result: core.MediaResult{Sentiment: "neutral", Logos: []core.Logo{{ID: "asiacell", Name: "Asiacell", Confidence: 0.9}}},
		Prov:   core.Provenance{Provider: "p", Model: "m", AnalyzedAt: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.entity_mentions WHERE content_id = 'media:m7'`); n != 1 {
		t.Fatalf("media mentions %d, want 1", n)
	}
}

// analysis.erasure.mode: "record" stores the request and deletes, redacts
// and suppresses nothing. "off" ignores it.
func TestErasureModes(t *testing.T) {
	s := testStore(t)
	s.ErasureMode = config.ErasureRecord
	ctx := context.Background()
	at := time.Now().UTC().Add(-2 * time.Hour)
	a := comment("fb:comment:1", "اسياسيل زين", at, "author-x")
	if _, err := s.Ingest(ctx, []*core.Item{a}, plan); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriteResults(ctx, []ItemResult{{Item: *a, Route: core.RouteComment, InputHash: a.InputHash(),
		Result: core.Result{Sentiment: "neutral"}, Prov: core.Provenance{Provider: "p", Model: "m", AnalyzedAt: time.Now()}}},
		RequestOutcome{}); err != nil {
		t.Fatal(err)
	}
	stats, err := s.Erase(ctx, core.Erasure{RequestID: "r1", Subject: "author", AuthorKey: []byte("author-x")}, "analysis")
	if err != nil || stats["recorded"] != 1 {
		t.Fatalf("record: %v %v", stats, err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.content_items WHERE text IS NOT NULL AND status = 'visible'`); n != 1 {
		t.Fatal("record mode deleted text")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.analyses`); n != 1 {
		t.Fatal("record mode deleted results")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.erased_subjects`); n != 0 {
		t.Fatal("record mode would suppress the author's later items")
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.erasures WHERE request_id = 'r1' AND mode = 'record' AND done_at IS NULL
		AND subject_key = $1`, hex.EncodeToString([]byte("author-x"))); n != 1 {
		t.Fatal("request not recorded with its subject")
	}
	// The author's later comment is kept, and a redaction from the
	// collector deletes nothing.
	red := comment("fb:comment:1", "", at, "author-x")
	red.Status = core.StatusRedacted
	st, err := s.Ingest(ctx, []*core.Item{comment("fb:comment:2", "نص جديد", at, "author-x"), red}, plan)
	if err != nil || st.Suppressed != 0 || st.New != 1 || st.Redacted != 1 {
		t.Fatalf("ingest in record mode: %+v %v", st, err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.content_items WHERE content_id = 'fb:comment:1' AND text IS NOT NULL`); n != 1 {
		t.Fatal("a redaction deleted text in record mode")
	}
	rows, err := s.RecordedErasures(ctx, 10)
	if err != nil || len(rows) != 1 || rows[0].RequestID != "r1" || rows[0].Done || rows[0].Mode != config.ErasureRecord {
		t.Fatalf("list %+v %v", rows, err)
	}
	if r, err := s.RecordedErasure(ctx, "r1"); err != nil || r.Subject != "author" || r.Done {
		t.Fatalf("read back %+v %v", r, err)
	}
	if _, err := s.RecordedErasure(ctx, "missing"); err == nil {
		t.Fatal("unknown request found")
	}
	// "off": nothing is stored or deleted.
	s.ErasureMode = config.ErasureOff
	if stats, err := s.Erase(ctx, core.Erasure{RequestID: "r2", Subject: "source", SourceID: "fb:page:1"}, "analysis"); err != nil || stats["ignored"] != 1 {
		t.Fatalf("off: %v %v", stats, err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.erasures WHERE request_id = 'r2'`); n != 0 {
		t.Fatal("off mode stored the request")
	}
}

// A re-scrape with the same text fills tag positions an older row lacks.
func TestUnchangedRescrapeKeepsTagSpans(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour)
	c := comment("fb:comment:1", "Sara Ahmed شوفي", at, "author-a")
	if _, err := s.Ingest(ctx, []*core.Item{c}, plan); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.content_items WHERE tag_spans IS NULL`); n != 1 {
		t.Fatal("spans stored for an item without tags")
	}
	again := comment("fb:comment:1", "Sara Ahmed شوفي", at, "author-a")
	again.RemoveSpans = []textnorm.Span{{Start: 0, End: len("Sara Ahmed")}}
	st, err := s.Ingest(ctx, []*core.Item{again}, plan)
	if err != nil || st.Unchanged != 1 {
		t.Fatalf("%+v %v", st, err)
	}
	if n := count(t, s, `SELECT count(*) FROM analysis.content_items WHERE tag_spans = '{0,10}'`); n != 1 {
		t.Fatal("unchanged re-scrape did not fill the tag spans")
	}
}

// TestRedactionKeepsText: owner D-098 (the master, 20 Dec). A comment fbs
// publishes as redacted keeps its stored text, media and results, in
// apply mode too; it is counted as redacted.
func TestRedactionKeepsText(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-2 * time.Hour)
	a := comment("fb:comment:1", "اسياسيل زين", at, "author-x")
	a.MediaIDs = []string{"fb:media:1"}
	if _, err := s.Ingest(ctx, []*core.Item{a}, plan); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriteResults(ctx, []ItemResult{{Item: *a, Route: core.RouteComment, InputHash: a.InputHash(),
		Result: core.Result{Sentiment: "neutral"}, Prov: core.Provenance{Provider: "p", Model: "m", AnalyzedAt: time.Now()}}},
		RequestOutcome{}); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{config.ErasureApply, config.ErasureRecord} {
		s.ErasureMode = mode
		red := comment("fb:comment:1", "", at, "author-x")
		red.Status = core.StatusRedacted
		st, err := s.Ingest(ctx, []*core.Item{red}, plan)
		if err != nil || st.Redacted != 1 {
			t.Fatalf("%s: %+v %v", mode, st, err)
		}
		if n := count(t, s, `SELECT count(*) FROM analysis.content_items WHERE content_id = 'fb:comment:1' AND text = 'اسياسيل زين'
			AND media_ids = '{fb:media:1}' AND status = 'visible'`); n != 1 {
			t.Fatalf("%s: a redaction changed the stored comment", mode)
		}
		if n := count(t, s, `SELECT count(*) FROM analysis.analyses WHERE content_id = 'fb:comment:1' AND is_current`); n != 1 {
			t.Fatalf("%s: a redaction deleted the result", mode)
		}
	}
}
