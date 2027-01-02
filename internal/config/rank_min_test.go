package config

import "testing"

// A higher top_min_score reads fewer comments; it deletes no counts.
func TestRankMin(t *testing.T) {
	for top, want := range map[int64]int64{0: 0, 1: 1, 3: 1, 50: 1} {
		if got := (AnalysisComments{TopMinScore: top}).RankMin(); got != want {
			t.Errorf("top_min_score %d: %d, want %d", top, got, want)
		}
	}
}
