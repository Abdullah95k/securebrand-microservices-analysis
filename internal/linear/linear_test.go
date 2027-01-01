package linear

import (
	"math"
	"math/rand/v2"
	"testing"
)

// cloud draws texts of three labels, the third rare, that differ in a few of
// 40 values and lie far from the middle together.
func cloud(seed uint64, n int) (x [][]float32, y []int) {
	r := rand.New(rand.NewPCG(seed, 7))
	for range n {
		k := 0
		switch a := r.Float64(); {
		case a < 0.05:
			k = 2
		case a < 0.5:
			k = 1
		}
		v := make([]float32, 40)
		for j := range v {
			v[j] = float32(3 + 0.1*r.NormFloat64())
		}
		v[5*k] += 0.25
		v[5*k+1] -= 0.25
		x, y = append(x, v), append(y, k)
	}
	return x, y
}

func TestLearn(t *testing.T) {
	x, y := cloud(1, 2000)
	tx, ty := cloud(2, 2000)
	m, hold, err := LearnBest(x, y, 3)
	if err != nil {
		t.Fatal(err)
	}
	s := m.Test(tx, ty)
	// The best there can be here is about 95 of 100.
	if s.Mean() < 90 || s.Texts != 2000 || s.Found[2] < 80 {
		t.Errorf("found %v, right %v with hold %v", s.Found, s.Right, hold)
	}
	again, _, err := LearnBest(x, y, 3)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range tx[:50] {
		k, sure := m.Read(v)
		k2, sure2 := again.Read(v)
		if k != k2 || sure != sure2 || sure < 1.0/3 || sure > 1 {
			t.Fatalf("label %d (%v), then %d (%v)", k, sure, k2, sure2)
		}
	}
	// Labels that say nothing about the vectors: no better than chance.
	r := rand.New(rand.NewPCG(3, 3))
	for i := range y {
		y[i] = r.IntN(3)
	}
	if m, _, err = LearnBest(x, y, 3); err != nil {
		t.Fatal(err)
	}
	if s := m.Test(tx, ty).Mean(); math.Abs(s-33) > 17 {
		t.Errorf("%.1f of 100 from labels by chance", s)
	}
}

func TestLearnRefuses(t *testing.T) {
	v := [][]float32{{1, 2}, {2, 1}}
	for what, err := range map[string]error{
		"nothing":        second(Learn(nil, nil, 2, 0)),
		"a label short":  second(Learn(v, []int{0}, 2, 0)),
		"a wrong label":  second(Learn(v, []int{0, 2}, 2, 0)),
		"a label unseen": second(Learn(v, []int{0, 0}, 2, 0)),
		"lengths differ": second(Learn([][]float32{{1, 2}, {2}}, []int{0, 1}, 2, 0)),
		"all the same":   second(Learn([][]float32{{1, 2}, {1, 2}}, []int{0, 1}, 2, 0)),
	} {
		if err == nil {
			t.Errorf("%s: no error", what)
		}
	}
	m, err := Learn(v, []int{0, 1}, 2, 0.001)
	if err != nil {
		t.Fatal(err)
	}
	if k, sure := m.Read([]float32{1}); k != 0 || sure != 0 {
		t.Errorf("a vector of another length is read as %d (%v)", k, sure)
	}
}

func second(_ *Model, err error) error { return err }
