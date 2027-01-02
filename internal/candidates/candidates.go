// Package candidates scores discovery's candidates (the owner, 20 Dec
// 2026): how relevant each account a discovery source finds is, so
// collectors check the best ones first. Nothing is dropped for a low score
// (owner D-092). Score v1 calls no model: keyword hits (the owner's list
// and its published variants) in the account's name, handle, bio and
// evidence; Iraq signals (the candidate's own rules, Iraqi places, Arabic
// or Kurdish script); tracked entities in the name, bio and evidence; the
// evidence's weight (sightings, distinct sources); and the share of the
// account's analysed posts that mention tracked entities, whose topics give
// its topic matches. Scores go out on analysis.candidate_score.v1.
package candidates

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"

	"google.golang.org/protobuf/proto"

	contracts "github.com/abdullah95k/securebrand-contracts"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// Version names the scoring rules: a change of weights or rules changes
// it, and every candidate's next score is published again.
const Version = "v1"

// Bands of the score (thresholds in analysis.candidates).
const (
	BandHigh   = "high"
	BandMedium = "medium"
	BandLow    = "low"
)

// Inputs the score can read (CandidateScore.inputs).
const (
	InputName     = "name"
	InputBio      = "bio"
	InputEvidence = "evidence"
	InputPosts    = "posts"
)

// Weights of score v1's signals. Each counts as an independent chance that
// the account is relevant; the score is 1 - Π(1 - weight × strength), so
// it stays between 0 and 1, every signal raises it, and none alone decides.
const (
	wKeywordName    = 0.5  // a keyword in the display name or handle
	wKeywordBio     = 0.35 // a keyword in the bio
	wKeywordEvid    = 0.25 // a keyword in the evidence (how it was found)
	wEntityName     = 0.6  // a tracked entity in the name or handle
	wEntityBio      = 0.4  // a tracked entity in the bio
	wEntityEvid     = 0.25 // a tracked entity in the evidence's keywords
	wCandidateRules = 0.3  // the candidate's own Iraq rules (discovery's check)
	wPlace          = 0.3  // an Iraqi place in the name, bio or evidence
	wScript         = 0.15 // Arabic or Kurdish script in the name
	wSources        = 0.3  // distinct sources that saw it (saturating)
	wSightings      = 0.15 // sightings (saturating)
	wPosts          = 0.6  // × the share of its posts mentioning tracked entities
	maxTopics       = 10
)

// Job scores the waiting candidates (the ingest role, every
// analysis.candidates.every).
type Job struct {
	Store    *store.Store
	Entities func() *entities.Registry
	Cfg      config.AnalysisCandidates
	// Everyday: an account found by a search for an everyday word, or for
	// one a person blocked, isn't found by a keyword
	// (analysis.keywords.discover.everyday.apply).
	Everyday bool
}

// Run scores waiting candidates: up to 20 batches, while batches come back
// full.
func (j *Job) Run(ctx context.Context) (store.CandidateRun, error) {
	var total store.CandidateRun
	terms, err := j.Store.CandidateKeywords(ctx)
	if err != nil {
		return total, err
	}
	s := &Scorer{Keywords: NewKeywords(terms), Entities: j.Entities(), High: j.Cfg.High, Medium: j.Cfg.Medium}
	if j.Everyday {
		if s.Nothing, err = j.Store.EverydayKeywordIDs(ctx); err != nil {
			return total, err
		}
	}
	for range 20 {
		run, err := j.Store.ScoreCandidates(ctx, j.Cfg.Batch, j.Cfg.RescoreEvery, j.Cfg.PostsWindow, j.Cfg.PostsLimit, s.Score)
		total.Scored += run.Scored
		total.Published += run.Published
		total.Unchanged += run.Unchanged
		total.Undecodable += run.Undecodable
		ametrics.CandidateScores.WithLabelValues("published").Add(float64(run.Published))
		ametrics.CandidateScores.WithLabelValues("unchanged").Add(float64(run.Unchanged))
		ametrics.CandidateScores.WithLabelValues("undecodable").Add(float64(run.Undecodable))
		if err != nil {
			return total, err
		}
		if run.Scored+run.Undecodable < j.Cfg.Batch {
			break
		}
	}
	if n, err := j.Store.CandidatesPending(ctx); err == nil {
		ametrics.CandidatesPending.Set(float64(n))
	} else {
		slog.Warn("analysis: candidates waiting not counted", "err", err)
	}
	return total, nil
}

// Scorer is score v1 over one snapshot of the keywords and the registry.
type Scorer struct {
	Keywords     *Keywords
	Entities     *entities.Registry
	High, Medium float64
	// Nothing: the keyword IDs that say nothing about an account.
	Nothing map[string]bool
}

// signals are what a candidate's score found.
type signals struct {
	keywordName, keywordBio, keywordEvid bool
	entityName, entityBio, entityEvid    bool
	candidateRules, place, script        bool
	sightings, sources                   float64
	postShare                            float64
}

func (g signals) score() float64 {
	miss := 1.0
	for _, p := range []float64{
		wKeywordName * b(g.keywordName), wKeywordBio * b(g.keywordBio), wKeywordEvid * b(g.keywordEvid),
		wEntityName * b(g.entityName), wEntityBio * b(g.entityBio), wEntityEvid * b(g.entityEvid),
		wCandidateRules * b(g.candidateRules), wPlace * b(g.place), wScript * b(g.script),
		wSources * (1 - math.Exp(-g.sources/3)), wSightings * (1 - math.Exp(-g.sightings/10)),
		wPosts * g.postShare,
	} {
		miss *= 1 - p
	}
	return round3(1 - miss)
}

func b(x bool) float64 {
	if x {
		return 1
	}
	return 0
}

func round3(x float64) float64 { return math.Round(x*1000) / 1000 }

// Score scores one candidate. It returns the score without its event ID,
// time, version or provenance (the store sets them), and the hash of what
// it read and found: the same hash is not published again.
func (s *Scorer) Score(in store.CandidateInput) (*analysisv1.CandidateScore, []byte) {
	m := in.Candidate
	var g signals
	kw := newSet()
	ents := newSet()
	places := newSet()

	// What was read.
	var inputs []string
	if in.Name != "" || in.Handle != "" {
		inputs = append(inputs, InputName)
	}
	if in.Bio != "" {
		inputs = append(inputs, InputBio)
	}
	if len(m.GetEvidence()) > 0 {
		inputs = append(inputs, InputEvidence)
	}
	if len(in.Posts) > 0 {
		inputs = append(inputs, InputPosts)
	}

	// Keywords: the owner's list and its variants, by their list ID.
	for _, id := range s.Keywords.Find(in.Name) {
		kw.add(id)
		g.keywordName = true
	}
	for _, id := range s.Keywords.FindHandle(in.Handle) {
		kw.add(id)
		g.keywordName = true
	}
	for _, id := range s.Keywords.Find(in.Bio) {
		kw.add(id)
		g.keywordBio = true
	}
	for _, id := range m.GetRelevance().GetMatchedKeywordIds() {
		if contracts.ValidKeywordID(id) && !s.Nothing[id] {
			kw.add(s.Keywords.ListID(id))
		}
	}
	for _, e := range m.GetEvidence() {
		if id := e.GetKeywordId(); contracts.ValidKeywordID(id) && !s.Nothing[id] {
			kw.add(s.Keywords.ListID(id))
			g.keywordEvid = true
		}
		for _, id := range s.Keywords.Find(e.GetKeyword()) {
			kw.add(id)
			g.keywordEvid = true
		}
		g.sightings += float64(max(1, e.GetSightings()))
		g.sources += float64(max(0, e.GetDistinctSources()))
	}

	// Entities: tracked ones and Iraqi places, by unambiguous aliases.
	find := func(text string, tracked *bool) {
		for _, x := range s.Entities.Find(text) {
			if x.Ambiguous {
				continue
			}
			if e, ok := s.entity(x.EntityID); ok && e.Type == "place" {
				places.add(e.ID)
				g.place = true
			}
			if x.Tracked {
				ents.add(x.EntityID)
				*tracked = true
			}
		}
	}
	find(in.Name, &g.entityName)
	find(in.Handle, &g.entityName)
	find(in.Bio, &g.entityBio)
	for _, e := range m.GetEvidence() {
		find(e.GetKeyword(), &g.entityEvid)
	}

	// Iraq signals: the candidate's own rules are kept as they are, and
	// the places and scripts found here are added.
	rules := newSet()
	for _, r := range m.GetRelevance().GetMatchedRules() {
		if r != "" {
			rules.add(r)
			g.candidateRules = true
		}
	}
	for _, p := range places.sorted() {
		rules.add("place-" + p)
	}
	if kurdish(in.Name) || kurdish(in.Bio) {
		rules.add("lang-ckb")
		g.script = g.script || kurdish(in.Name)
	}
	if sc := textnorm.Script(in.Name); in.Name != "" && (sc == "arabic" || sc == "mixed") {
		rules.add("script-arabic")
		g.script = true
	}

	// Posts: the share mentioning tracked entities; their topics, by the
	// share of posts that have each.
	var matches []*analysisv1.TopicMatch
	if n := len(in.Posts); n > 0 {
		tracked := 0
		topicPosts := map[string]int{}
		for _, p := range in.Posts {
			for _, id := range p.EntityIDs {
				if s.tracked(id) {
					tracked++
					break
				}
			}
			seen := map[string]bool{}
			for _, t := range p.Topics {
				if t != "" && !seen[t] {
					seen[t] = true
					topicPosts[t]++
				}
			}
		}
		g.postShare = float64(tracked) / float64(n)
		for t, c := range topicPosts {
			matches = append(matches, &analysisv1.TopicMatch{TopicId: t, Score: float32(round3(float64(c) / float64(n))), MatchedBy: "ai"})
		}
		sort.Slice(matches, func(i, j int) bool {
			if matches[i].Score != matches[j].Score {
				return matches[i].Score > matches[j].Score
			}
			return matches[i].TopicId < matches[j].TopicId
		})
		if len(matches) > maxTopics {
			matches = matches[:maxTopics]
		}
	}
	var topicIDs []string
	for _, t := range matches {
		topicIDs = append(topicIDs, t.TopicId)
	}

	score := g.score()
	band := s.band(score)
	rel := &contentv1.Relevance{MatchedKeywordIds: kw.sorted(), MatchedRules: rules.sorted(), Score: proto.Float64(score)}
	if band != BandLow {
		// Low leaves "relevant" unset: undecided, never "drop it".
		rel.Relevant = proto.Bool(true)
	}
	sc := &analysisv1.CandidateScore{
		TargetPlatform:   m.GetTargetPlatform(),
		Account:          s.account(in),
		Relevance:        rel,
		Topics:           topicIDs,
		Band:             band,
		TopicMatches:     matches,
		MatchedEntityIds: ents.sorted(),
		Inputs:           inputs,
	}
	return sc, s.hash(sc)
}

// entity looks an entity up in the registry snapshot (none before the
// first load).
func (s *Scorer) entity(id string) (*entities.Entity, bool) {
	if s.Entities == nil {
		return nil, false
	}
	return s.Entities.Get(id)
}

func (s *Scorer) tracked(id string) bool {
	e, ok := s.entity(id)
	return ok && e.Tracked
}

func (s *Scorer) band(score float64) string {
	switch {
	case score >= s.High:
		return BandHigh
	case score >= s.Medium:
		return BandMedium
	}
	return BandLow
}

// account is the candidate's account reference on its target platform,
// with the ID, names and link found for it where the record has none.
func (s *Scorer) account(in store.CandidateInput) *contentv1.AccountRef {
	a := &contentv1.AccountRef{}
	if r := in.Candidate.GetAccount(); r != nil {
		a = proto.Clone(r).(*contentv1.AccountRef)
	}
	tp := in.Candidate.GetTargetPlatform()
	a.Platform = tp
	if a.Id == "" && strings.HasPrefix(in.AccountID, tp+":account:") {
		a.Id = in.AccountID
	}
	if a.Handle == "" {
		a.Handle = in.Handle
	}
	if a.DisplayName == "" {
		a.DisplayName = in.Name
	}
	if a.Url == "" {
		a.Url = in.URL
	}
	return a
}

// hash covers the score as it would go out (without event ID, time,
// version or provenance), the rules' version and the bands.
func (s *Scorer) hash(sc *analysisv1.CandidateScore) []byte {
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(sc)
	if err != nil {
		return nil // never: a plain message
	}
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s\x00%g\x00%g\x00", Version, s.High, s.Medium) // a hash never fails to write
	h.Write(b)
	return h.Sum(nil)
}

// kurdish reports letters only Kurdish (Sorani) writes in Arabic script.
func kurdish(s string) bool {
	return strings.ContainsAny(s, "ڕڵۆێە")
}

type set map[string]bool

func newSet() set { return set{} }

func (s set) add(x string) {
	if x != "" {
		s[x] = true
	}
}

func (s set) sorted() []string {
	if len(s) == 0 {
		return nil
	}
	out := make([]string, 0, len(s))
	for x := range s {
		out = append(out, x)
	}
	sort.Strings(out)
	return out
}

// Keywords finds the owner's keywords and their current variants in text,
// by whole words after normalisation (the entity matcher's rules: a
// leading Arabic clitic is also tried off), and returns their list IDs.
// A variant marked ambiguous, or found to be an everyday word, never counts
// on its own.
type Keywords struct {
	reg     *entities.Registry
	joined  map[string]string // a spelling without its spaces (handles) -> list ID
	variant map[string]string // variant ID -> list ID
}

// NewKeywords builds the matcher.
func NewKeywords(terms []store.KeywordTerm) *Keywords {
	k := &Keywords{joined: map[string]string{}, variant: map[string]string{}}
	var ents []entities.Entity
	var aliases []entities.Alias
	for _, t := range terms {
		t.Ambiguous = t.Ambiguous || t.Everyday
		if t.VariantID == "" {
			ents = append(ents, entities.Entity{ID: t.KeywordID, Name: t.Spelling})
		} else {
			k.variant[t.VariantID] = t.KeywordID
			aliases = append(aliases, entities.Alias{Alias: t.Spelling, EntityID: t.KeywordID, Ambiguous: t.Ambiguous})
		}
		if t.Ambiguous {
			continue
		}
		// Handles run words together ("zainiraq"): long enough spellings
		// are also matched that way, as the whole handle.
		if j := strings.ReplaceAll(textnorm.Normalize(t.Spelling), " ", ""); len([]rune(j)) >= 5 {
			if _, ok := k.joined[j]; !ok {
				k.joined[j] = t.KeywordID
			}
		}
	}
	k.reg = entities.New(ents, aliases, nil)
	return k
}

// Find returns the list IDs of the keywords in text.
func (k *Keywords) Find(text string) []string {
	if k == nil || strings.TrimSpace(text) == "" {
		return nil
	}
	var out []string
	for _, m := range k.reg.Find(text) {
		if !m.Ambiguous {
			out = append(out, m.EntityID)
		}
	}
	return out
}

// FindHandle is Find for a handle: its parts ("zain_iraq"), and the whole
// handle against spellings run together ("zainiraq").
func (k *Keywords) FindHandle(handle string) []string {
	if k == nil || handle == "" {
		return nil
	}
	out := k.Find(handle)
	if id, ok := k.joined[strings.ReplaceAll(textnorm.Normalize(handle), " ", "")]; ok {
		out = append(out, id)
	}
	return out
}

// ListID is the list ID of a keyword ID: a variant's keyword, else the ID
// itself.
func (k *Keywords) ListID(id string) string {
	if k != nil {
		if l, ok := k.variant[id]; ok {
			return l
		}
	}
	return id
}
