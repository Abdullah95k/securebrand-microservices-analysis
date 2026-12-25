package candidates

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"
	discoveryv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/discovery/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/adapter"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

func testStore(t *testing.T) *store.Store {
	t.Helper()
	db := testenv.Postgres(t)
	if err := store.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	loc, _ := time.LoadLocation("Asia/Baghdad")
	s := store.New(db, loc)
	s.ErasureMode = config.ErasureApply
	return s
}

type outRec struct {
	key     string
	payload []byte
}

func outboxRecs(t *testing.T, s *store.Store) []outRec {
	t.Helper()
	rows, err := s.DB.Query(context.Background(), `SELECT key, payload FROM analysis.outbox WHERE topic = $1 ORDER BY id`,
		topics.AnalysisCandidateScore)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []outRec
	for rows.Next() {
		var r outRec
		if err := rows.Scan(&r.key, &r.payload); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func decodeScore(t *testing.T, b []byte) *analysisv1.CandidateScore {
	t.Helper()
	var sc analysisv1.CandidateScore
	if err := proto.Unmarshal(b, &sc); err != nil {
		t.Fatal(err)
	}
	if err := conformance.CandidateScore(&sc, conformance.Options{Production: true}); err != nil {
		t.Fatalf("conformance: %v", err)
	}
	return &sc
}

func TestCandidateScoresPublished(t *testing.T) {
	s := testStore(t)
	started := int(time.Now().Unix() / 60)
	ctx := context.Background()
	if err := s.EnsureWindow(ctx, time.Now(), 1, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SyncKeywords(ctx, []store.Keyword{{ID: kwBrand, Keyword: "Fakecell", Group: "fakecell", Language: "en"}}); err != nil {
		t.Fatal(err)
	}
	reg := testScorer().Entities
	job := &Job{Store: s, Entities: func() *entities.Registry { return reg }, Cfg: config.AnalysisCandidates{Enabled: true,
		Batch: 10, Every: time.Minute, RescoreEvery: time.Hour, High: 0.7, Medium: 0.4, PostsWindow: 24 * time.Hour, PostsLimit: 50}}

	// The account's profile, with a bio, then a candidate known only by
	// its handle (as the contract's sample).
	n, err := s.UpsertAccountProfiles(ctx, []core.AccountProfile{{Account: core.Account{ID: "fb:account:9001", Platform: "facebook",
		Handle: "fake.shop", DisplayName: "Fake Shop"}, Bio: "وكيل Fakecell في البصرة", Version: 10}})
	if err != nil || n != 1 {
		t.Fatalf("profiles %d, %v", n, err)
	}
	m := &discoveryv1.Candidate{EventId: "evt-cand-1", TargetPlatform: "fb", Account: &contentv1.AccountRef{Platform: "fb", Handle: "Fake.Shop"},
		FoundAt: timestamppb.Now(), FoundBy: "yts", Source: discoveryv1.Source_SOURCE_PROFILE_LINK,
		Evidence:  []*discoveryv1.Evidence{{ContentId: "yt:account:UCfake", Via: "about_panel", Sightings: 2, DistinctSources: 1}},
		Relevance: &contentv1.Relevance{Score: proto.Float64(5.5), MatchedRules: []string{"stated-country-IQ"}}}
	raw, _ := proto.Marshal(m)
	c := adapter.FromCandidate(m, raw)
	c.Key = "fb|fake.shop-key" // the record's own Kafka key
	if n, err := s.UpsertCandidates(ctx, []core.Candidate{*c}); err != nil || n != 1 {
		t.Fatalf("candidates %d, %v", n, err)
	}

	run, err := job.Run(ctx)
	if err != nil || run.Published != 1 {
		t.Fatalf("run %+v, %v", run, err)
	}
	recs := outboxRecs(t, s)
	if len(recs) != 1 || recs[0].key != "fb|fake.shop-key" {
		t.Fatalf("outbox %v: one score keyed as the candidate record", recs)
	}
	sc := decodeScore(t, recs[0].payload)
	v1 := int(sc.GetProvenance().GetAnalysisVersion())
	if sc.GetCandidateEventId() != "evt-cand-1" || v1 < started || sc.GetProvenance().GetRoute() != store.RouteCandidates {
		t.Errorf("candidate event %q, provenance %v", sc.GetCandidateEventId(), sc.GetProvenance())
	}
	if a := sc.GetAccount(); a.GetId() != "fb:account:9001" || a.GetDisplayName() != "Fake Shop" || a.GetHandle() != "Fake.Shop" {
		t.Errorf("account %v: found by handle, its ID and name filled", a)
	}
	if got := sc.GetInputs(); !slices.Equal(got, []string{InputName, InputBio, InputEvidence}) {
		t.Errorf("inputs %v", got)
	}
	if !slices.Equal(sc.GetRelevance().GetMatchedKeywordIds(), []string{kwBrand}) || !slices.Contains(sc.GetRelevance().GetMatchedRules(), "place-basra") {
		t.Errorf("relevance %v: the bio's keyword and place", sc.GetRelevance())
	}
	first := sc.GetRelevance().GetScore()
	var stored int
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.candidate_scores WHERE candidate_key = $1 AND version = $3
		AND account_id = 'fb:account:9001' AND band = $2`, "fb|fake.shop-key", sc.GetBand(), v1).Scan(&stored); err != nil || stored != 1 {
		t.Fatalf("stored scores %d, %v", stored, err)
	}

	// Nothing new: nothing scored, nothing sent.
	if run, err := job.Run(ctx); err != nil || run.Scored != 0 {
		t.Fatalf("second run %+v, %v", run, err)
	}
	// The same record again changes nothing; an older profile is ignored.
	if n, err := s.UpsertCandidates(ctx, []core.Candidate{*c}); err != nil || n != 0 {
		t.Fatalf("same record: %d, %v", n, err)
	}
	if n, err := s.UpsertAccountProfiles(ctx, []core.AccountProfile{{Account: core.Account{ID: "fb:account:9001", Platform: "facebook"},
		Bio: "old", Version: 9}}); err != nil || n != 0 {
		t.Fatalf("older profile written: %d, %v", n, err)
	}

	// A new bio scores it again: the next version, a lower score. Here
	// after a restore from a backup, whose counter was behind.
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.candidates SET version = 3`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `DELETE FROM analysis.candidate_scores`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertAccountProfiles(ctx, []core.AccountProfile{{Account: core.Account{ID: "fb:account:9001", Platform: "facebook",
		Handle: "fake.shop"}, Bio: "متجر", Version: 11}}); err != nil {
		t.Fatal(err)
	}
	if run, err := job.Run(ctx); err != nil || run.Published != 1 {
		t.Fatalf("after the bio: %+v, %v", run, err)
	}
	recs = outboxRecs(t, s)
	sc2 := decodeScore(t, recs[len(recs)-1].payload)
	if int(sc2.GetProvenance().GetAnalysisVersion()) < v1 || sc2.GetRelevance().GetScore() >= first {
		t.Errorf("version %d, score %v after %v", sc2.GetProvenance().GetAnalysisVersion(), sc2.GetRelevance().GetScore(), first)
	}
	// A partial profile never blanks the bio.
	if _, err := s.UpsertAccountProfiles(ctx, []core.AccountProfile{{Account: core.Account{ID: "fb:account:9001", Platform: "facebook"},
		Version: 12, Partial: true}}); err != nil {
		t.Fatal(err)
	}
	var bio string
	if err := s.DB.QueryRow(ctx, `SELECT bio FROM analysis.accounts WHERE account_id = 'fb:account:9001'`).Scan(&bio); err != nil || bio != "متجر" {
		t.Fatalf("bio %q, %v", bio, err)
	}

	// Scored again after rescore_every: the same score is not sent again.
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.candidates SET dirty = false, checked_at = now() - interval '2 hours'`); err != nil {
		t.Fatal(err)
	}
	before := len(outboxRecs(t, s))
	if run, err := job.Run(ctx); err != nil || run.Scored != 1 || run.Unchanged != 1 {
		t.Fatalf("rescore %+v, %v", run, err)
	}
	if got := len(outboxRecs(t, s)); got != before {
		t.Errorf("outbox %d after an unchanged rescore, want %d", got, before)
	}

	// Erasing the account's personal data (owner D-098) removes its
	// candidate and scores, and a tombstone forgets its score on the
	// compacted topic.
	s.ErasureKey = []byte(strings.Repeat("k", 32))
	stats, err := s.ErasePersonal(ctx, core.PersonalErasure{RequestID: "req-cand-1", Subject: core.ErasureAccount, Platform: "fb",
		SubjectID: "fb:account:9001", ReplacementID: "fb:account:erased:c1"}, "sb-analysis")
	if err != nil || stats["candidates"] != 1 {
		t.Fatalf("erasure %v, %v", stats, err)
	}
	recs = outboxRecs(t, s)
	if last := recs[len(recs)-1]; last.key != "fb|fake.shop-key" || last.payload != nil {
		t.Errorf("last record %q (%d bytes), want a tombstone", last.key, len(last.payload))
	}
	var left int
	if err := s.DB.QueryRow(ctx, `SELECT (SELECT count(*) FROM analysis.candidates) + (SELECT count(*) FROM analysis.candidate_scores)`).Scan(&left); err != nil || left != 0 {
		t.Errorf("rows left %d, %v", left, err)
	}
}

// The account's analysed posts: the share mentioning tracked entities, and
// their topics, from the current analyses within the window.
func TestCandidatePostsRead(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	if err := s.EnsureWindow(ctx, now, 1, 1); err != nil {
		t.Fatal(err)
	}
	post := func(id string, at time.Time, current bool, version int, topics []string, ents ...string) {
		t.Helper()
		if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.analyses (created_at, content_id, version, is_current, purpose, platform,
				source_id, kind, route, lane, provider, model, prompt_version, taxonomy_version, schema_version, input_hash,
				analyzed_at, topics, result)
			VALUES ($1, $2, $3, $4, 'current', 'facebook', 'fb:account:77', 'post', 'post', 'batch', 'test', 'm', 'p', 't', 's',
				'\x00', now(), $5, '{}')`, at, id, version, current, topics); err != nil {
			t.Fatal(err)
		}
		for i, e := range ents {
			if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.entity_mentions (created_at, content_id, version, ord, day, platform,
					source_id, kind, entity_id, name, entity_type, sentiment)
				VALUES ($1, $2, $3, $4, $6, 'facebook', 'fb:account:77', 'post', $5, $5, 'brand', 'neutral')`,
				at, id, version, i, e, at.Format(time.DateOnly)); err != nil {
				t.Fatal(err)
			}
		}
	}
	post("fb:post:1", now.Add(-time.Hour), true, 1, []string{"services.telecom"}, "ent-fakecell")
	post("fb:post:2", now.Add(-2*time.Hour), true, 1, []string{"commerce.retail"}, "ent-other")
	post("fb:post:3", now.Add(-3*time.Hour), false, 1, []string{"old.topic"}, "ent-fakecell") // an older version
	post("fb:post:3", now.Add(-3*time.Hour), true, 2, nil)
	post("fb:post:4", now.Add(-30*time.Hour), true, 1, []string{"too.old"}, "ent-fakecell") // outside the window

	if _, err := s.UpsertAccountProfiles(ctx, []core.AccountProfile{{Account: core.Account{ID: "fb:account:77", Platform: "facebook",
		Handle: "some.page"}, Version: 1}}); err != nil {
		t.Fatal(err)
	}
	m := &discoveryv1.Candidate{EventId: "evt-cand-77", TargetPlatform: "fb", Account: &contentv1.AccountRef{Id: "fb:account:77"},
		FoundAt: timestamppb.Now(), Source: discoveryv1.Source_SOURCE_MENTION}
	raw, _ := proto.Marshal(m)
	if _, err := s.UpsertCandidates(ctx, []core.Candidate{*adapter.FromCandidate(m, raw)}); err != nil {
		t.Fatal(err)
	}
	reg := testScorer().Entities
	job := &Job{Store: s, Entities: func() *entities.Registry { return reg }, Cfg: config.AnalysisCandidates{Enabled: true,
		Batch: 10, Every: time.Minute, RescoreEvery: time.Hour, High: 0.7, Medium: 0.4, PostsWindow: 24 * time.Hour, PostsLimit: 50}}
	if run, err := job.Run(ctx); err != nil || run.Published != 1 {
		t.Fatalf("run %+v, %v", run, err)
	}
	recs := outboxRecs(t, s)
	sc := decodeScore(t, recs[0].payload)
	if recs[0].key != "fb|fb:account:77" {
		t.Errorf("key %q: a record without a key gets the target platform and account reference", recs[0].key)
	}
	if got := sc.GetInputs(); !slices.Equal(got, []string{InputName, InputPosts}) {
		t.Errorf("inputs %v", got)
	}
	want := map[string]float32{"services.telecom": 0.333, "commerce.retail": 0.333}
	if len(sc.GetTopicMatches()) != len(want) {
		t.Fatalf("topic matches %v", sc.GetTopicMatches())
	}
	for _, tm := range sc.GetTopicMatches() {
		if want[tm.GetTopicId()] != tm.GetScore() || tm.GetMatchedBy() != "ai" {
			t.Errorf("topic match %v", tm)
		}
	}
	// One post of three mentions a tracked entity: 0.6 × 1/3.
	if got := sc.GetRelevance().GetScore(); got != 0.2 {
		t.Errorf("score %v, want 0.2", got)
	}
	if len(sc.GetMatchedEntityIds()) != 0 {
		t.Errorf("entities %v: posts don't add to the name, bio and evidence's entities", sc.GetMatchedEntityIds())
	}
}

// TestCandidateKnownByIDOnly: an account found with an ID and nothing else
// (no name, handle, bio, evidence or analysed post) gets a score that read
// nothing, low and not dropped; it doesn't hold up the others of its batch
// (25 Dec: its empty inputs were refused by the table, and every batch with
// it failed).
func TestCandidateKnownByIDOnly(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	if err := s.EnsureWindow(ctx, time.Now(), 1, 1); err != nil {
		t.Fatal(err)
	}
	reg := testScorer().Entities
	job := &Job{Store: s, Entities: func() *entities.Registry { return reg }, Cfg: config.AnalysisCandidates{Enabled: true,
		Batch: 10, Every: time.Minute, RescoreEvery: time.Hour, High: 0.7, Medium: 0.4, PostsWindow: 24 * time.Hour, PostsLimit: 50}}
	var cs []core.Candidate
	for i, a := range []*contentv1.AccountRef{{Platform: "yt", Id: "yt:account:UCbare"}, {Platform: "yt", Id: "yt:account:UCnamed", DisplayName: "Fake Shop"}} {
		m := &discoveryv1.Candidate{EventId: fmt.Sprintf("evt-bare-%d", i), TargetPlatform: "yt", Account: a, FoundAt: timestamppb.Now(),
			FoundBy: "yts", Source: discoveryv1.Source_SOURCE_PROFILE_LINK}
		raw, err := proto.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		c := adapter.FromCandidate(m, raw)
		c.Key = a.GetId()
		cs = append(cs, *c)
	}
	if n, err := s.UpsertCandidates(ctx, cs); err != nil || n != 2 {
		t.Fatalf("candidates %d, %v", n, err)
	}
	if run, err := job.Run(ctx); err != nil || run.Published != 2 {
		t.Fatalf("run %+v, %v: want both scored", run, err)
	}
	for _, r := range outboxRecs(t, s) {
		sc := decodeScore(t, r.payload)
		want := []string{InputName}
		if r.key == "yt:account:UCbare" {
			want = nil
		}
		if !slices.Equal(sc.GetInputs(), want) || sc.GetBand() != BandLow {
			t.Errorf("%s: inputs %v, band %q: want %v and low", r.key, sc.GetInputs(), sc.GetBand(), want)
		}
	}
	if n, err := s.CandidatesPending(ctx); err != nil || n != 0 {
		t.Errorf("%d still waiting, %v", n, err)
	}
}
