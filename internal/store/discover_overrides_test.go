package store

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	contracts "github.com/abdullah95k/securebrand-contracts"
	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// takeOverrides runs a lifecycle pass that publishes, and takes the
// analysis.keyword_overrides.v1 records it wrote, keyed by override ID,
// each checked against the contract (production mode).
func takeOverrides(t *testing.T, s *Store) (map[string]*analysisv1.KeywordOverride, Settled) {
	t.Helper()
	ctx := context.Background()
	st, err := s.SettleDiscovered(ctx, time.Now(), Lifecycle{ExpireAfter: 45 * 24 * time.Hour, Publish: true})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := s.DB.Query(ctx, `DELETE FROM analysis.outbox WHERE topic = $1 RETURNING key, type, payload`, topics.AnalysisKeywordOverrides)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]*analysisv1.KeywordOverride{}
	for rows.Next() {
		var key, typ string
		var b []byte
		if err := rows.Scan(&key, &typ, &b); err != nil {
			t.Fatal(err)
		}
		m := &analysisv1.KeywordOverride{}
		mustUnmarshal(t, b, m)
		if typ != "securebrand.analysis.v1.KeywordOverride" || m.GetOverrideId() != key {
			t.Fatalf("record %s (%s): %v", key, typ, m)
		}
		if err := conformance.KeywordOverride(m, conformance.Options{Production: true}); err != nil {
			t.Fatalf("%s fails the contract: %v (%v)", key, err, m)
		}
		out[key] = m
	}
	return out, st
}

// TestPublishKeywordOverrides (contracts v1.10.0): every pin and block
// goes out on analysis.keyword_overrides.v1 when set and once more when
// lifted, at its next version, with the portal's action IDs; one set
// before its language was kept takes its term's, or waits off the topic
// when it has no term.
func TestPublishKeywordOverrides(t *testing.T) {
	s := testStore(t)
	testenv.VersionsFromOne(t, s.DB)
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.DB.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO analysis.keywords (keyword_id, keyword, grp, language) VALUES ('zain-iraq:ar:زين', 'زين', 'zain-iraq', 'ar')`)
	// Two blocks from before v1.10.0, without a language: one on a term
	// discovery found (in Sorani), one on a term never found.
	exec(`INSERT INTO analysis.discovered_keywords (grp, term, kind, source, spelling, keyword_id, state)
		VALUES ('zain-iraq', 'باقه', 'phrase', 'phrase', 'باقة', $1, 'blocked')`, contracts.KeywordID("zain-iraq", "ckb", "باقة"))
	exec(`INSERT INTO analysis.keyword_overrides (grp, term, spelling, action, by_whom, note) VALUES ('', 'باقه', 'باقة', 'block', 'cli', 'too broad'),
		('', 'شي', 'شي', 'block', 'cli', NULL)`)
	setPin := uuid.NewString()
	pin := Override{Group: "zain-iraq", Term: "#زين_الجديد", Spelling: "#زين_الجديد", Kind: "hashtag", Action: "pin", By: "u1",
		Language: "ar", Script: "arabic", KeywordID: contracts.KeywordID("zain-iraq", "ar", "#زين_الجديد"), ActionID: setPin}
	if _, err := s.AddKeywordOverride(ctx, pin); err != nil {
		t.Fatal(err)
	}

	got, st := takeOverrides(t, s)
	if len(got) != 2 || st.Overrides != 2 || st.OverridesWaiting != 1 {
		t.Fatalf("first pass: %d records, %+v", len(got), st)
	}
	var blockKey, pinKey string
	for k, m := range got {
		if m.GetKind() == analysisv1.KeywordOverrideKind_KEYWORD_OVERRIDE_KIND_BLOCK {
			blockKey = k
		} else {
			pinKey = k
		}
	}
	if b := got[blockKey]; b.GetGroup() != "" || b.GetKeywordId() != "" || b.GetLanguage() != "ckb" || b.GetNote() != "too broad" ||
		b.GetSetByActionId() != "" || b.GetVersion() != 1 || b.GetEventId() != blockKey+":1" || b.GetLiftedAt() != nil {
		t.Fatalf("old block: %v", b)
	}
	if p := got[pinKey]; p.GetGroup() != "zain-iraq" || p.GetLanguage() != "ar" || p.GetKeywordId() != pin.KeywordID ||
		p.GetSetByActionId() != setPin || p.GetVersion() != 1 || p.GetSpelling() != "#زين_الجديد" {
		t.Fatalf("pin: %v", p)
	}
	if again, st := takeOverrides(t, s); len(again) != 0 || st.OverridesWaiting != 1 {
		t.Fatalf("a second pass sent %d records (%+v)", len(again), st)
	}

	// The portal blocks the pinned term: the pin goes out lifted, by that
	// action, and the block is new.
	block := uuid.NewString()
	if lifted, err := s.AddKeywordOverride(ctx, Override{Group: "zain-iraq", Term: pin.Term, Spelling: pin.Spelling, Kind: "hashtag",
		Action: "block", By: "u2", Language: "ar", ActionID: block}); err != nil || !lifted {
		t.Fatalf("block the pinned term: %v %v", lifted, err)
	}
	got, _ = takeOverrides(t, s)
	if p := got[pinKey]; p == nil || p.GetLiftedAt() == nil || p.GetLiftedByActionId() != block || p.GetVersion() != 2 ||
		p.GetEventId() != pinKey+":2" {
		t.Fatalf("lifted pin: %v", p)
	}
	if len(got) != 2 {
		t.Fatalf("after the block: %d records, want the lifted pin and the block", len(got))
	}
	// The CLI unblocks: lifted, with no action ID.
	if ok, err := s.LiftKeywordOverride(ctx, Override{Group: "zain-iraq", Term: pin.Term, Action: "block", By: "cli"}); err != nil || !ok {
		t.Fatalf("unblock: %v %v", ok, err)
	}
	got, _ = takeOverrides(t, s)
	if len(got) != 1 {
		t.Fatalf("after the unblock: %d records", len(got))
	}
	for _, b := range got {
		if b.GetKind() != analysisv1.KeywordOverrideKind_KEYWORD_OVERRIDE_KIND_BLOCK || b.GetLiftedAt() == nil ||
			b.GetLiftedByActionId() != "" || b.GetSetByActionId() != block || b.GetVersion() != 2 {
			t.Fatalf("lifted block: %v", b)
		}
	}
}
