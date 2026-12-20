package adapter

import (
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"
	discoveryv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/discovery/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// The contract's account and candidate samples become the candidate
// scores' inputs.
func TestCandidateInputSamples(t *testing.T) {
	d := NewDecoder([]string{"content"})
	if d.CandidateTopics() != nil {
		t.Fatal("candidate topics read without analysis.candidates.enabled")
	}
	d.Candidates = true
	if got := d.CandidateTopics(); !slices.Equal(got, []string{topics.ContentAccount, topics.DiscoveryCandidate}) {
		t.Fatalf("candidate topics %v", got)
	}
	if slices.Contains(d.ContentTopics(), topics.DiscoveryCandidate) || slices.Contains(d.ItemTopics(), topics.ContentAccount) {
		t.Fatal("candidate inputs among the item topics (paused with the queue)")
	}

	var acc contentv1.Account
	sample(t, "account.fb.json", &acc)
	b, _ := proto.Marshal(&acc)
	evs, err := d.Decode(topics.ContentAccount, b)
	if err != nil || len(evs) != 1 || evs[0].Account == nil {
		t.Fatalf("account: %v, %v", evs, err)
	}
	a := evs[0].Account
	if a.ID != "fb:account:100064000000001" || a.Platform != "facebook" || a.Handle != "fake.brand" || a.DisplayName != "Fake Brand Iraq" ||
		a.Bio != "Example bio text" || a.Version != acc.GetEnvelope().GetVersion() || a.Partial {
		t.Fatalf("account %+v", a)
	}

	var cand discoveryv1.Candidate
	sample(t, "candidate.yt-to-fb.json", &cand)
	b, _ = proto.Marshal(&cand)
	evs, err = d.Decode(topics.DiscoveryCandidate, b)
	if err != nil || len(evs) != 1 || evs[0].Candidate == nil {
		t.Fatalf("candidate: %v, %v", evs, err)
	}
	c := evs[0].Candidate
	if c.TargetPlatform != "fb" || c.Handle != "fake.other" || c.AccountID != "" || c.EventID != "evt-cand-0001" ||
		c.FoundAt.IsZero() || c.Key != "fb|fake.other" || string(c.Record) != string(b) {
		t.Fatalf("candidate %+v", c)
	}

	// Records that name no account can't be scored: undecodable.
	b, _ = proto.Marshal(&discoveryv1.Candidate{EventId: "e", TargetPlatform: "fb", Account: &contentv1.AccountRef{DisplayName: "x"}})
	if _, err := d.Decode(topics.DiscoveryCandidate, b); err == nil {
		t.Error("candidate without an account reference decoded")
	}
	b, _ = proto.Marshal(&contentv1.Account{Handle: "x"})
	if _, err := d.Decode(topics.ContentAccount, b); err == nil {
		t.Error("account without envelope.id decoded")
	}
}
