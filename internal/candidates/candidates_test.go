package candidates

import (
	"bytes"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	contracts "github.com/abdullah95k/securebrand-contracts"
	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"
	discoveryv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/discovery/v1"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// Made-up names only: no real keyword list, account or post.
var (
	kwBrand   = contracts.KeywordID("fakecell", "en", "Fakecell")
	kwVariant = contracts.KeywordID("fakecell", "ar", "فيككل")
	kwJoined  = contracts.KeywordID("fake-net", "en", "Fake Net Iraq")
)

func testScorer() *Scorer {
	reg := entities.New([]entities.Entity{
		{ID: "ent-fakecell", Name: "Fakecell", NameAR: "فيكسيل", Type: "brand", Tracked: true},
		{ID: "ent-other", Name: "Otherco", Type: "brand"},
		{ID: "basra", Name: "Basra", NameAR: "البصرة", Type: "place"},
	}, []entities.Alias{{Alias: "الشبكة", EntityID: "ent-fakecell", Ambiguous: true}}, nil)
	kw := NewKeywords([]store.KeywordTerm{
		{KeywordID: kwBrand, Spelling: "Fakecell"},
		{KeywordID: kwBrand, Spelling: "فيككل", VariantID: kwVariant},
		{KeywordID: kwBrand, Spelling: "fc", VariantID: contracts.KeywordID("fakecell", "en", "fc"), Ambiguous: true},
		{KeywordID: kwJoined, Spelling: "Fake Net Iraq"},
	})
	return &Scorer{Keywords: kw, Entities: reg, High: 0.7, Medium: 0.4}
}

func candidate(acc *contentv1.AccountRef, ev ...*discoveryv1.Evidence) *discoveryv1.Candidate {
	return &discoveryv1.Candidate{EventId: "evt-cand-1", TargetPlatform: "fb", Account: acc,
		FoundAt: timestamppb.Now(), Source: discoveryv1.Source_SOURCE_MENTION, Evidence: ev}
}

// finish fills what the store adds, and checks the contract.
func finish(t *testing.T, sc *analysisv1.CandidateScore) {
	t.Helper()
	sc.EventId = "evt-score-1"
	sc.CandidateEventId = "evt-cand-1"
	sc.ScoredAt = timestamppb.Now()
	sc.Provenance = &analysisv1.Provenance{Producer: "sb-analysis", AnalyzedAt: sc.ScoredAt, AnalysisVersion: 1}
	if err := conformance.CandidateScore(sc, conformance.Options{Production: true}); err != nil {
		t.Fatalf("conformance: %v", err)
	}
}

func TestStrongCandidate(t *testing.T) {
	s := testScorer()
	m := candidate(&contentv1.AccountRef{Handle: "fakecell_basra", DisplayName: "Fakecell البصرة"},
		&discoveryv1.Evidence{KeywordId: kwVariant, Keyword: "فيككل", Sightings: 4, DistinctSources: 3})
	m.Relevance = &contentv1.Relevance{Score: proto.Float64(5.5), MatchedRules: []string{"stated-country-IQ"},
		MatchedKeywordIds: []string{"not an id", kwBrand}}
	sc, hash := s.Score(store.CandidateInput{Key: "fb|fakecell_basra", Candidate: m,
		Handle: m.Account.Handle, Name: m.Account.DisplayName})
	finish(t, sc)
	if sc.GetBand() != BandHigh || sc.GetRelevance().GetScore() < 0.9 || !sc.GetRelevance().GetRelevant() {
		t.Errorf("band %s, score %v, relevant %v", sc.GetBand(), sc.GetRelevance().GetScore(), sc.GetRelevance().Relevant)
	}
	if got := sc.GetRelevance().GetMatchedKeywordIds(); !slices.Equal(got, []string{kwBrand}) {
		t.Errorf("keywords %v: the variant's and the name's hits are the list's ID, an invalid ID is left out", got)
	}
	if got := sc.GetMatchedEntityIds(); !slices.Equal(got, []string{"ent-fakecell"}) {
		t.Errorf("entities %v", got)
	}
	for _, r := range []string{"stated-country-IQ", "place-basra", "script-arabic"} {
		if !slices.Contains(sc.GetRelevance().GetMatchedRules(), r) {
			t.Errorf("rule %s missing from %v", r, sc.GetRelevance().GetMatchedRules())
		}
	}
	if got := sc.GetInputs(); !slices.Equal(got, []string{InputName, InputEvidence}) {
		t.Errorf("inputs %v", got)
	}
	if a := sc.GetAccount(); a.GetPlatform() != "fb" || a.GetHandle() != "fakecell_basra" {
		t.Errorf("account %v: on the target platform", a)
	}
	if m.Account.GetPlatform() != "" {
		t.Error("the candidate's own record was changed")
	}
	if len(hash) != 32 {
		t.Errorf("hash %x", hash)
	}
}

func TestWeakCandidateIsLowNotDropped(t *testing.T) {
	s := testScorer()
	m := candidate(&contentv1.AccountRef{Handle: "some.person"})
	sc, _ := s.Score(store.CandidateInput{Candidate: m, Handle: "some.person"})
	finish(t, sc)
	if sc.GetBand() != BandLow || sc.GetRelevance().Relevant != nil || sc.GetRelevance().Score == nil {
		t.Errorf("band %s, relevant %v, score %v: low keeps its score and leaves relevant unset", sc.GetBand(),
			sc.GetRelevance().Relevant, sc.GetRelevance().Score)
	}
	if got := sc.GetInputs(); !slices.Equal(got, []string{InputName}) {
		t.Errorf("inputs %v", got)
	}
}

func TestAmbiguousNeverCountsAlone(t *testing.T) {
	s := testScorer()
	m := candidate(&contentv1.AccountRef{DisplayName: "fc الشبكة"})
	sc, _ := s.Score(store.CandidateInput{Candidate: m, Name: "fc الشبكة"})
	if len(sc.GetRelevance().GetMatchedKeywordIds()) != 0 || len(sc.GetMatchedEntityIds()) != 0 {
		t.Errorf("keywords %v, entities %v from ambiguous spellings", sc.GetRelevance().GetMatchedKeywordIds(), sc.GetMatchedEntityIds())
	}
}

// TestEverydayWordsSayNothing: an account found by a search for an everyday
// word isn't found by a keyword; the same evidence under any other ID is. An
// everyday variant counts only beside another, as an ambiguous one.
func TestEverydayWordsSayNothing(t *testing.T) {
	found := contracts.KeywordID("fakecell", "ar", "كلمة عادية")
	m := candidate(&contentv1.AccountRef{Handle: "some.person"}, &discoveryv1.Evidence{KeywordId: found, Keyword: "كلمة عادية", Sightings: 1})
	m.Relevance = &contentv1.Relevance{MatchedKeywordIds: []string{found}}
	in := store.CandidateInput{Candidate: m, Handle: "some.person"}
	s := testScorer()
	with, _ := s.Score(in)
	s.Nothing = map[string]bool{found: true}
	without, _ := s.Score(in)
	finish(t, without)
	if a, b := with.GetRelevance().GetScore(), without.GetRelevance().GetScore(); a < 0.25 || b >= 0.25 {
		t.Errorf("score %v with the word, %v without", a, b)
	}
	if n := len(without.GetRelevance().GetMatchedKeywordIds()); n != 0 {
		t.Errorf("%d keywords of an everyday word", n)
	}

	term := store.KeywordTerm{KeywordID: kwBrand, Spelling: "فيككل", VariantID: kwVariant}
	for _, everyday := range []bool{false, true} {
		term.Everyday = everyday
		s := testScorer()
		s.Keywords = NewKeywords([]store.KeywordTerm{{KeywordID: kwBrand, Spelling: "Fakecell"}, term})
		sc, _ := s.Score(store.CandidateInput{Candidate: candidate(&contentv1.AccountRef{DisplayName: "فيككل"}), Name: "فيككل"})
		if got := len(sc.GetRelevance().GetMatchedKeywordIds()) > 0; got == everyday {
			t.Errorf("everyday %v: counted alone %v", everyday, got)
		}
	}
}

func TestHandleRunTogether(t *testing.T) {
	s := testScorer()
	m := candidate(&contentv1.AccountRef{Handle: "FakeNetIraq"})
	sc, _ := s.Score(store.CandidateInput{Candidate: m, Handle: "FakeNetIraq"})
	if got := sc.GetRelevance().GetMatchedKeywordIds(); !slices.Equal(got, []string{kwJoined}) {
		t.Errorf("keywords %v", got)
	}
}

func TestBioAndPosts(t *testing.T) {
	s := testScorer()
	m := candidate(&contentv1.AccountRef{Id: "fb:account:1", DisplayName: "Some Shop"})
	in := store.CandidateInput{Candidate: m, AccountID: "fb:account:1", Name: "Some Shop", Bio: "وكيل فيككل في البصرة",
		Posts: []store.PostSignal{
			{EntityIDs: []string{"ent-fakecell"}, Topics: []string{"services.telecom", "services.telecom"}},
			{EntityIDs: []string{"ent-other"}, Topics: []string{"services.telecom", "commerce.retail"}},
			{Topics: []string{"commerce.retail"}},
			{EntityIDs: []string{"ent-fakecell", "ent-other"}},
		}}
	sc, hash := s.Score(in)
	finish(t, sc)
	if got := sc.GetInputs(); !slices.Equal(got, []string{InputName, InputBio, InputPosts}) {
		t.Errorf("inputs %v", got)
	}
	if !slices.Contains(sc.GetRelevance().GetMatchedRules(), "place-basra") || !slices.Equal(sc.GetRelevance().GetMatchedKeywordIds(), []string{kwBrand}) {
		t.Errorf("rules %v, keywords %v: the bio is read", sc.GetRelevance().GetMatchedRules(), sc.GetRelevance().GetMatchedKeywordIds())
	}
	want := []*analysisv1.TopicMatch{
		{TopicId: "commerce.retail", Score: 0.5, MatchedBy: "ai"},
		{TopicId: "services.telecom", Score: 0.5, MatchedBy: "ai"},
	}
	if len(sc.GetTopicMatches()) != len(want) {
		t.Fatalf("topic matches %v", sc.GetTopicMatches())
	}
	for i, w := range want {
		if !proto.Equal(sc.GetTopicMatches()[i], w) {
			t.Errorf("topic match %d: %v, want %v", i, sc.GetTopicMatches()[i], w)
		}
	}
	if !slices.Equal(sc.GetTopics(), []string{"commerce.retail", "services.telecom"}) {
		t.Errorf("topics %v", sc.GetTopics())
	}
	if got := sc.GetAccount().GetId(); got != "fb:account:1" {
		t.Errorf("account id %q", got)
	}
	// Same input, same hash; a different bio, a different one.
	if _, h := s.Score(in); !bytes.Equal(h, hash) {
		t.Error("hash differs for the same input")
	}
	in.Bio = "متجر"
	if _, h := s.Score(in); bytes.Equal(h, hash) {
		t.Error("hash unchanged after the bio changed")
	}
}

func TestKurdishAndNoRegistry(t *testing.T) {
	s := testScorer()
	s.Entities = nil // before the registry's first load
	m := candidate(&contentv1.AccountRef{Handle: "dengi.hawler", DisplayName: "دەنگی هەولێر"})
	sc, _ := s.Score(store.CandidateInput{Candidate: m, Handle: "dengi.hawler", Name: "دەنگی هەولێر",
		Posts: []store.PostSignal{{EntityIDs: []string{"ent-fakecell"}}}})
	finish(t, sc)
	for _, r := range []string{"lang-ckb", "script-arabic"} {
		if !slices.Contains(sc.GetRelevance().GetMatchedRules(), r) {
			t.Errorf("rule %s missing from %v", r, sc.GetRelevance().GetMatchedRules())
		}
	}
}

func TestBands(t *testing.T) {
	s := testScorer()
	for _, c := range []struct {
		score float64
		band  string
	}{{0, BandLow}, {0.399, BandLow}, {0.4, BandMedium}, {0.699, BandMedium}, {0.7, BandHigh}, {1, BandHigh}} {
		if got := s.band(c.score); got != c.band {
			t.Errorf("band(%v) = %s, want %s", c.score, got, c.band)
		}
	}
	if got := (signals{}).score(); got != 0 {
		t.Errorf("no signal scores %v", got)
	}
	all := signals{true, true, true, true, true, true, true, true, true, 100, 100, 1}
	if got := all.score(); got <= 0.99 || got > 1 {
		t.Errorf("every signal scores %v", got)
	}
}
