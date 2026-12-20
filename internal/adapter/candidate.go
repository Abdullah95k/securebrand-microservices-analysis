package adapter

import (
	"errors"
	"strings"

	"google.golang.org/protobuf/proto"

	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"
	discoveryv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/discovery/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// The candidate scores' inputs (analysis.candidates.enabled): an account's
// own record (content.account.v1) gives its names and bio, and
// discovery.candidate.v1 the accounts to score.

func decodeCandidateInput(topic string, value []byte) ([]Event, error) {
	switch topic {
	case topics.ContentAccount:
		var m contentv1.Account
		if err := proto.Unmarshal(value, &m); err != nil {
			return nil, err
		}
		a := FromContractAccount(&m)
		if a == nil {
			return nil, errors.New("account without envelope.id")
		}
		return []Event{{Account: a}}, nil
	case topics.DiscoveryCandidate:
		var m discoveryv1.Candidate
		if err := proto.Unmarshal(value, &m); err != nil {
			return nil, err
		}
		c := FromCandidate(&m, value)
		if c == nil {
			return nil, errors.New("candidate without target platform or account")
		}
		return []Event{{Candidate: c}}, nil
	}
	return nil, nil
}

// FromContractAccount maps an account's record: its ID, names, link and
// bio. nil when it has no ID.
func FromContractAccount(m *contentv1.Account) *core.AccountProfile {
	env := m.GetEnvelope()
	if env.GetId() == "" {
		return nil
	}
	return &core.AccountProfile{
		Account: core.Account{ID: env.GetId(), Platform: PlatformName(env.GetPlatform()), Handle: m.GetHandle(),
			DisplayName: m.GetDisplayName(), URL: m.GetUrl()},
		Bio:         strings.TrimSpace(m.GetBio().GetText()),
		BioLanguage: m.GetBio().GetPlatformLanguage(),
		Version:     env.GetVersion(),
		Partial:     env.GetPartial(),
	}
}

// FromCandidate keeps a candidate as received (value), with what finds it
// again: its target platform, account ID and handle. nil when it names no
// target platform or no account.
func FromCandidate(m *discoveryv1.Candidate, value []byte) *core.Candidate {
	a := m.GetAccount()
	if m.GetTargetPlatform() == "" || a == nil || a.GetId() == "" && a.GetHandle() == "" && a.GetUrl() == "" && a.GetNativeId() == "" {
		return nil
	}
	return &core.Candidate{Key: candidateKey(m), TargetPlatform: m.GetTargetPlatform(), AccountID: a.GetId(),
		Handle: a.GetHandle(), EventID: m.GetEventId(), FoundAt: ts(m.GetFoundAt()), Record: value}
}

// candidateKey is the key of a candidate record that came without one: its
// target platform and the best account reference it has (ID, native ID,
// handle or URL). The consumer replaces it with the record's own key, which
// the score goes out with.
func candidateKey(m *discoveryv1.Candidate) string {
	a := m.GetAccount()
	ref := a.GetId()
	for _, r := range []string{a.GetNativeId(), a.GetHandle(), a.GetUrl()} {
		if ref == "" {
			ref = r
		}
	}
	return m.GetTargetPlatform() + "|" + ref
}
