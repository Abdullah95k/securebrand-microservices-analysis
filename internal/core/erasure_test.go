package core

import (
	"testing"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/location"
)

// An erased author's replacement carries nothing of it: not its name, nor
// what its name stated about where it is (D-101).
func TestReplaceAccountDropsAuthorLocation(t *testing.T) {
	it := &Item{SourceID: "tt:account:9", AuthorID: "tt:account:1", AuthorKey: []byte("tt:account:1"), AuthorNameRead: true,
		AuthorLocation: []location.Observation{{Kind: analysisv1.LocationSignalKind_LOCATION_SIGNAL_KIND_NAME, Country: "IQ"}},
		Accounts:       []Account{{ID: "tt:account:1", DisplayName: "قناة العراق"}}}
	if !it.ReplaceAccount("tt:account:1", "tt:account:erased:r1") {
		t.Fatal("nothing replaced")
	}
	if it.AuthorID != "tt:account:erased:r1" || it.AuthorNameRead || it.AuthorLocation != nil || len(it.Accounts) != 0 {
		t.Errorf("replaced: %+v", it)
	}
	// Another account replaced: the author's stay.
	it = &Item{SourceID: "tt:account:9", AuthorID: "tt:account:1", AuthorNameRead: true,
		AuthorLocation: []location.Observation{{Kind: analysisv1.LocationSignalKind_LOCATION_SIGNAL_KIND_NAME, Country: "IQ"}}}
	it.ReplaceAccount("tt:account:9", "tt:account:erased:r2")
	if !it.AuthorNameRead || len(it.AuthorLocation) != 1 {
		t.Errorf("the author's went with the source: %+v", it)
	}
}
