package main

import (
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/configs"
)

// Next to a running fbs the analysis creates only its own topics: an fbs
// topic in the list would have its retention reset to this copy's value.
func TestOwnTopicsOnly(t *testing.T) {
	b, err := configs.FS.ReadFile("topics.yaml")
	if err != nil {
		t.Fatal(err)
	}
	specs, replicas, err := ownTopics(b, 3)
	if err != nil {
		t.Fatal(err)
	}
	if replicas <= 0 || len(specs) == 0 {
		t.Fatalf("replicas %d, %d topics", replicas, len(specs))
	}
	seen := map[string]bool{}
	for _, s := range specs {
		seen[s.Name] = true
		if s.Partitions > 3 {
			t.Errorf("%s: %d partitions over the cap", s.Name, s.Partitions)
		}
		if s.Name[:3] == "fb." || s.Name[:4] == "fbs." {
			t.Errorf("fbs topic %s in the analysis list", s.Name)
		}
	}
	for _, want := range []string{"analysis.result.v1", "analysis.author.v1", "analysis.keyword_variants.v1", "analysis.candidate_score.v1",
		"analysis.discovered_keywords.v1", "content.post.v1", "content.comment.v1", "content.account.v1", "discovery.candidate.v1",
		"content.metrics.v1", "analysis.account_location.v1", "analysis.audience_mix.v1", "analysis.text_vectors.v1"} {
		if !seen[want] {
			t.Errorf("%s missing", want)
		}
	}
	for _, s := range specs {
		compacted := s.Name == "analysis.keyword_variants.v1" || s.Name == "analysis.candidate_score.v1" ||
			s.Name == "analysis.discovered_keywords.v1" || s.Name == "analysis.account_location.v1" ||
			s.Name == "analysis.audience_mix.v1"
		if want := map[bool]string{true: "compact", false: ""}[compacted]; s.Cleanup != want {
			t.Errorf("%s: cleanup %q, want %q", s.Name, s.Cleanup, want)
		}
	}
}
