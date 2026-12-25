package store

import (
	"context"
	"testing"

	"google.golang.org/protobuf/proto"

	contracts "github.com/abdullah95k/securebrand-contracts"
	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// TestKeywordVariantsPublished: a run's variants are published on
// analysis.keyword_variants.v1 as the whole set, keyed by keyword ID, and
// pass the contract's conformance check; a keyword never run publishes
// nothing; a keyword that leaves the list after it was published gets a
// tombstone (a record without a payload, drained with no value); one that
// comes back has its current set published again, under a new event ID.
func TestKeywordVariantsPublished(t *testing.T) {
	s := testStore(t)
	testenv.VersionsFromOne(t, s.DB)
	ctx := context.Background()
	zain := Keyword{ID: contracts.KeywordID("zain", "ar", "زين"), Keyword: "زين", Group: "zain", Language: "ar"}
	baghdad := Keyword{ID: "baghdad:en:baghdad", Keyword: "Baghdad", Group: "baghdad", Language: "en"}
	if sy, err := s.SyncKeywords(ctx, []Keyword{zain, baghdad}); err != nil || sy.Added != 2 || sy.Republished+sy.Tombstoned != 0 {
		t.Fatalf("first sync: %+v %v", sy, err)
	}
	if n := len(keywordRecords(t, s)); n != 0 {
		t.Fatalf("%d records before any run", n)
	}
	a := KeywordVariant{ID: contracts.KeywordID("zain", "ar-Latn", "zain"), Spelling: "zain", Language: "ar-Latn", Script: "latin", Kind: "arabizi", Confidence: 0.7}
	b := KeywordVariant{ID: contracts.KeywordID("zain", "ar", "#زين"), Spelling: "#زين", Language: "ar", Script: "arabic", Kind: "hashtag", Confidence: 0.9, Ambiguous: true}
	c := KeywordVariant{ID: contracts.KeywordID("zain", "en", "Zain Iraq"), Spelling: "Zain Iraq", Language: "en", Script: "latin", Kind: "other", Confidence: 0.8}
	if _, err := s.WriteKeywordVariants(ctx, "kw1", "anthropic", "claude-haiku-5-5", map[string][]KeywordVariant{zain.ID: {a, b}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriteKeywordVariants(ctx, "kw1", "anthropic", "claude-haiku-5-5", map[string][]KeywordVariant{zain.ID: {b, c}}); err != nil {
		t.Fatal(err)
	}
	recs := keywordRecords(t, s)
	if len(recs) != 2 {
		t.Fatalf("%d records after two runs", len(recs))
	}
	first, second := recs[0].msg, recs[1].msg
	for _, r := range recs {
		if r.key != zain.ID || r.typ != "securebrand.analysis.v1.KeywordVariants" || r.msg == nil {
			t.Fatalf("record %+v", r)
		}
		if err := conformance.KeywordVariants(r.msg, conformance.Options{Production: true}); err != nil {
			t.Fatalf("conformance: %v", err)
		}
	}
	if first.GetVersion() != 1 || len(first.GetVariants()) != 2 || second.GetVersion() != 2 {
		t.Fatalf("versions %d, %d", first.GetVersion(), second.GetVersion())
	}
	// The latest record is the whole current set: b and c, the most
	// confident first; a, no longer given, is not in it.
	v := second.GetVariants()
	if len(v) != 2 || v[0].GetKeywordId() != b.ID || v[0].GetKind() != analysisv1.VariantKind_VARIANT_KIND_HASHTAG || !v[0].GetAmbiguous() ||
		v[1].GetKind() != analysisv1.VariantKind_VARIANT_KIND_OTHER || v[1].GetScript() != "latin" || v[0].GetConfidence() != 0.9 {
		t.Fatalf("variants %+v", v)
	}
	pv := second.GetProvenance()
	if second.GetSpelling() != "زين" || second.GetGroup() != "zain" || second.GetLanguage() != "ar" || len(second.GetInputHash()) != 64 ||
		pv.GetProvider() != "anthropic" || pv.GetModel() != "claude-haiku-5-5" || pv.GetPromptVersion() != "kw1" || pv.GetRoute() != "keywords" ||
		pv.GetAnalysisVersion() != 2 || pv.GetInputHash() != second.GetInputHash() || !second.GetGeneratedAt().AsTime().Equal(pv.GetAnalyzedAt().AsTime()) {
		t.Fatalf("record %+v", second)
	}

	// zain leaves the list: a tombstone. baghdad, never run, stays quiet
	// when it leaves later.
	if sy, err := s.SyncKeywords(ctx, []Keyword{baghdad}); err != nil || sy.Unlisted != 1 || sy.Tombstoned != 1 {
		t.Fatalf("zain off: %+v %v", sy, err)
	}
	recs = keywordRecords(t, s)
	if len(recs) != 3 || recs[2].key != zain.ID || recs[2].msg != nil {
		t.Fatalf("tombstone: %+v", recs)
	}
	// zain back, baghdad off: zain's current set again, nothing for baghdad.
	if sy, err := s.SyncKeywords(ctx, []Keyword{zain}); err != nil || sy.Relisted != 1 || sy.Republished != 1 || sy.Unlisted != 1 || sy.Tombstoned != 0 {
		t.Fatalf("zain back: %+v %v", sy, err)
	}
	recs = keywordRecords(t, s)
	if len(recs) != 4 || recs[3].msg == nil || recs[3].msg.GetVersion() != 2 || len(recs[3].msg.GetVariants()) != 2 ||
		recs[3].msg.GetEventId() == second.GetEventId() {
		t.Fatalf("republished: %+v", recs)
	}

	// The relay gets the tombstone with no value.
	var nilPayloads, all int
	if _, _, err := s.DrainOutbox(ctx, 100, func(_ context.Context, rs []OutboxRecord) []error {
		for _, r := range rs {
			if r.Topic == topics.AnalysisKeywordVariants {
				all++
				if r.Payload == nil {
					nilPayloads++
				}
			}
		}
		return make([]error, len(rs))
	}); err != nil {
		t.Fatal(err)
	}
	if all != 4 || nilPayloads != 1 {
		t.Fatalf("drained %d records, %d without a value", all, nilPayloads)
	}
}

type keywordRecord struct {
	key, typ string
	msg      *analysisv1.KeywordVariants // nil: a tombstone
}

func keywordRecords(t *testing.T, s *Store) []keywordRecord {
	t.Helper()
	rows, err := s.DB.Query(context.Background(), `SELECT key, type, payload FROM analysis.outbox WHERE topic = $1 ORDER BY id`,
		topics.AnalysisKeywordVariants)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []keywordRecord
	for rows.Next() {
		var r keywordRecord
		var b []byte
		if err := rows.Scan(&r.key, &r.typ, &b); err != nil {
			t.Fatal(err)
		}
		if b != nil {
			r.msg = &analysisv1.KeywordVariants{}
			if err := proto.Unmarshal(b, r.msg); err != nil {
				t.Fatal(err)
			}
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
