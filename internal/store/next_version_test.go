package store

import (
	"context"
	"testing"
	"time"

	contracts "github.com/abdullah95k/securebrand-contracts"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// TestNextVersion: one more, and at least the time in minutes; the rule in
// Go and the one in the database are the same.
func TestNextVersion(t *testing.T) {
	s := testStore(t)
	var now time.Time
	if err := s.DB.QueryRow(context.Background(), `SELECT now()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	minutes := int(now.Unix() / 60)
	for v, want := range map[int]int{0: minutes, 3: minutes, minutes - 1: minutes, minutes: minutes + 1, minutes + 10: minutes + 11} {
		if got := nextVersion(v, now); got != want {
			t.Errorf("after %d: %d, want %d", v, got, want)
		}
		var got int
		var at time.Time
		if err := s.DB.QueryRow(context.Background(), `SELECT analysis.next_version($1), now()`, v).Scan(&got, &at); err != nil {
			t.Fatal(err)
		}
		if want := nextVersion(v, at); got != want {
			t.Errorf("in the database after %d: %d, want %d", v, got, want)
		}
	}
}

// TestVersionsAfterRestore: after a restore from a backup, whose counters
// are behind what was sent, the next record of every counted topic beats
// the ones sent before. Results and media: TestVersionsStartFromTheTime;
// candidate scores: the candidates package; faces:
// TestFaceVersionsAfterRestore.
func TestVersionsAfterRestore(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	started := uint32(time.Now().Unix() / 60) // #nosec G115 -- the time in minutes
	restored := func(table, column string) {
		t.Helper()
		if _, err := s.DB.Exec(ctx, `UPDATE analysis.`+table+` SET `+column+` = 3`); err != nil {
			t.Fatal(err)
		}
	}
	check := func(what string, v uint32) {
		t.Helper()
		if v < started {
			t.Errorf("%s: version %d, want at least the time in minutes (%d)", what, v, started)
		}
	}

	// A keyword's variants.
	zain := Keyword{ID: contracts.KeywordID("zain", "ar", "زين"), Keyword: "زين", Group: "zain", Language: "ar"}
	if _, err := s.SyncKeywords(ctx, []Keyword{zain}); err != nil {
		t.Fatal(err)
	}
	restored("keywords", "version")
	v := KeywordVariant{ID: contracts.KeywordID("zain", "ar-Latn", "zain"), Spelling: "zain", Language: "ar-Latn", Script: "latin",
		Kind: "arabizi", Confidence: 0.7}
	if _, err := s.WriteKeywordVariants(ctx, "kw1", "p", "m", map[string][]KeywordVariant{zain.ID: {v}}); err != nil {
		t.Fatal(err)
	}
	if recs := keywordRecords(t, s); len(recs) != 1 || len(recs[0].msg.GetVariants()) != 1 {
		t.Fatalf("variants: %v", recs)
	} else {
		check("keyword variants", recs[0].msg.GetVersion())
	}

	// A pin set, then lifted, and the term it makes active.
	pin := Override{Group: "zain", Term: "#زين_الجديد", Spelling: "#زين_الجديد", Kind: "hashtag", Action: "pin", By: "u1",
		Language: "ar", Script: "arabic", KeywordID: contracts.KeywordID("zain", "ar", "#زين_الجديد")}
	settle := func(what string) {
		t.Helper()
		got, _ := takeOverrides(t, s)
		if len(got) != 1 {
			t.Fatalf("%s: %d overrides", what, len(got))
		}
		for _, m := range got {
			check("override, "+what, m.GetVersion())
		}
		terms := outboxOf(t, s, topics.AnalysisDiscoveredKeywords, func() *analysisv1.DiscoveredKeyword { return &analysisv1.DiscoveredKeyword{} })
		if len(terms) == 0 {
			t.Fatalf("%s: the term did not go out", what)
		}
		check("discovered keyword, "+what, terms[0].GetVersion())
		if _, err := s.DB.Exec(ctx, `DELETE FROM analysis.outbox`); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.AddKeywordOverride(ctx, pin); err != nil {
		t.Fatal(err)
	}
	settle("pinned")
	for _, table := range []string{"keyword_overrides", "discovered_keywords"} {
		restored(table, "version")
		restored(table, "published_version")
	}
	if ok, err := s.LiftKeywordOverride(ctx, pin); err != nil || !ok {
		t.Fatalf("lift: %v %v", ok, err)
	}
	settle("lifted")

	// An organisation's acknowledgement.
	storeSet(t, s, portalSet("e1", "fb:account:1/own"), false, ClientSetResult{Outcome: ClientSetStored, Accounts: 1, Added: 1})
	check("acknowledgement", lastAck(t, s, 1).GetProvenance().GetAnalysisVersion())
	restored("portal_clients", "ack_version")
	storeSet(t, s, portalSet("e2", "tt:account:2/own"), false, ClientSetResult{Outcome: ClientSetStored, Accounts: 1, Added: 1, Removed: 1})
	check("acknowledgement", lastAck(t, s, 1).GetProvenance().GetAnalysisVersion())
}
