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

// The defaults leave the order of comments as it was.
func TestSampleFirstOff(t *testing.T) {
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if o := c.Analysis.Comments; o.SampleFirst || o.TopLaterBelow != 3 {
		t.Errorf("sample_first %v, top_later_below %d; want off, and 3 for when it is on", o.SampleFirst, o.TopLaterBelow)
	}
}
