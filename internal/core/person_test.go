package core

import "testing"

// TestPersonNumber: the contract's rule for person:<n>, with the examples
// given to the portal.
func TestPersonNumber(t *testing.T) {
	for ref, want := range map[string]int64{
		"0d3c7a52-6f0e-4c1b-9a77-2f1f4be0c9d1": 5734437062649366,
		"00000000-0000-4000-8000-000000000001": 629687815516849,
	} {
		if got := PersonNumber(ref); got != want || got >= 1<<53 {
			t.Errorf("PersonNumber(%s) = %d, want %d", ref, got, want)
		}
	}
}
