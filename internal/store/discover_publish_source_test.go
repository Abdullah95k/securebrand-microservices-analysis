package store

import (
	"testing"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
)

// TestContractSource: PINNED only while the pin holds; a term added by a
// pin and no longer pinned goes out by its own form.
func TestContractSource(t *testing.T) {
	for _, c := range []struct {
		stored, spelling, entity string
		pinned                   bool
		want                     analysisv1.DiscoverySource
	}{
		{"pinned", "#زين_الجديد", "", true, analysisv1.DiscoverySource_DISCOVERY_SOURCE_PINNED},
		{"pinned", "#زين_الجديد", "", false, analysisv1.DiscoverySource_DISCOVERY_SOURCE_HASHTAG},
		{"pinned", "زين كاش", "", false, analysisv1.DiscoverySource_DISCOVERY_SOURCE_PHRASE},
		{"pinned", "زين", "entity:zain", false, analysisv1.DiscoverySource_DISCOVERY_SOURCE_ENTITY},
		{"hashtag", "#عرض", "", true, analysisv1.DiscoverySource_DISCOVERY_SOURCE_HASHTAG},
		{"rising", "عرض", "", false, analysisv1.DiscoverySource_DISCOVERY_SOURCE_RISING},
		{"entity", "زين", "entity:zain", false, analysisv1.DiscoverySource_DISCOVERY_SOURCE_ENTITY},
		{"", "عرض", "", false, analysisv1.DiscoverySource_DISCOVERY_SOURCE_PHRASE},
		{"", "عرض", "", true, analysisv1.DiscoverySource_DISCOVERY_SOURCE_PINNED},
	} {
		if got := contractSource(c.stored, c.pinned, c.spelling, c.entity); got != c.want {
			t.Errorf("contractSource(%q, %v, %q, %q) = %v, want %v", c.stored, c.pinned, c.spelling, c.entity, got, c.want)
		}
	}
}
