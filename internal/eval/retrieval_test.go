package eval

import (
	"bytes"
	"context"
	"math"
	"strings"
	"testing"
)

func TestAUC(t *testing.T) {
	for _, c := range []struct {
		scores []float64
		pos    []bool
		want   float64
	}{
		{[]float64{0.9, 0.8, 0.2, 0.1}, []bool{true, true, false, false}, 1},
		{[]float64{0.9, 0.8, 0.2, 0.1}, []bool{false, false, true, true}, 0},
		{[]float64{0.5, 0.5, 0.5, 0.5}, []bool{true, false, true, false}, 0.5},
		// 3 of the 4 comparisons are right.
		{[]float64{0.9, 0.3, 0.5, 0.1}, []bool{true, true, false, false}, 0.75},
		{[]float64{0.9}, []bool{true}, 0.5},
	} {
		if got := auc(c.scores, c.pos); !near(got, c.want) {
			t.Errorf("auc(%v, %v) = %v, want %v", c.scores, c.pos, got, c.want)
		}
	}
}

// angles gives each text a vector at a set angle, so its closeness to the
// others is known.
type angles map[string]float64

func (a angles) Embed(_ context.Context, texts []string) ([][]float32, int, error) {
	out := make([][]float32, len(texts))
	for i, t := range texts {
		d, ok := a[t]
		if !ok {
			panic("no vector for " + t)
		}
		out[i] = []float32{float32(2 * math.Cos(d*math.Pi/180)), float32(2 * math.Sin(d*math.Pi/180))}
	}
	return out, len(texts), nil
}

func TestRetrieval(t *testing.T) {
	pairs := []Pair{
		{ID: "1", A: "a1", B: "b1", Same: SameStory},
		{ID: "2", A: "a2", B: "b2", Same: SameStory},
		{ID: "3", A: "a3", B: "b3", Same: SameTopic},
		{ID: "4", A: "a4", B: "b4", Same: Different},
		{ID: "5", A: "a1", B: "b4", Same: Different},
		{ID: "6", A: "a2", B: "b3", Same: Different},
	}
	// b1 is nearest to a1; for a2, b3 is nearer than b2.
	v := angles{"a1": 0, "b1": 5, "a2": 50, "b2": 60, "a3": 80, "b3": 52, "a4": 120, "b4": 170, "q: a1": 5, "q: a2": 60}
	got, err := Retrieval(context.Background(), "m", v, pairs, "", 4)
	if err != nil {
		t.Fatal(err)
	}
	// Same story: 5 and 10 degrees apart; the rest 28, 50, 170 and 2.
	if got.Dims != 2 || got.Story != 2 || got.Topic != 1 || got.Others != 3 || !near(got.StoryAUC, 0.75) ||
		got.Queries != 2 || !near(got.Recall1, 0.5) || !near(got.Recall10, 1) || !near(got.MRR, 0.75) || got.Texts != 8 || got.Tokens != 8 {
		t.Errorf("scores: %+v", got)
	}
	// With the instruction before the question, both come first.
	if got, err = Retrieval(context.Background(), "m", v, pairs, "q: ", 100); err != nil || !near(got.Recall1, 1) || got.Texts != 10 {
		t.Errorf("with a prefix: %+v, %v", got, err)
	}
	var b bytes.Buffer
	WriteRetrievalReport(&b, []RetrievalScores{got})
	if !strings.Contains(b.String(), "| m | 2 | 2 / 1 / 3 | 75.0 (") {
		t.Error(b.String())
	}
	for _, bad := range [][]Pair{{{A: "a1", B: "b1", Same: "yes"}}, {{A: "a1", B: "b1", Same: SameStory}}, {{A: "", B: "b1", Same: Different}}} {
		if _, err := Retrieval(context.Background(), "m", v, bad, "", 4); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestGroupF1(t *testing.T) {
	scores := []float64{0.95, 0.94, 0.9, 0.91, 0.3, 0.35, 0.2, 0.1}
	pos := []bool{true, true, true, true, false, false, false, false}
	f, at := groupF1(scores, pos)
	if f.TP+f.FN != 4 || f.F1 < 0.85 || at < 0.35 || at > 0.95 {
		t.Errorf("F1 %+v at %v", f, at)
	}
}
