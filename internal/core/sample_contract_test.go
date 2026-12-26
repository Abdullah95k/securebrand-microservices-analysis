package core

import (
	"fmt"
	"testing"

	contracts "github.com/abdullah95k/securebrand-contracts"
)

// TestInSampleIsTheContracts: consumers tell the comments drawn by the
// contract's copy of the rule (v1.19.1). A change here must go there first.
func TestInSampleIsTheContracts(t *testing.T) {
	in := 0
	for i := range 20000 {
		id := fmt.Sprintf("tt:comment:%d", i)
		if InSample(id, 0.10) {
			in++
		}
		if InSample(id, 0.10) != contracts.InCommentSample(id, 0.10) {
			t.Fatalf("%s: %v here, not in the contract", id, InSample(id, 0.10))
		}
	}
	if in < 1800 || in > 2200 {
		t.Fatalf("%d of 20,000 drawn", in)
	}
}
