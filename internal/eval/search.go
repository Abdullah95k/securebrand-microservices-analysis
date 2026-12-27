package eval

import (
	"math"
	"math/rand/v2"
	"sort"
)

// SearchSet is questions with one right answer each among Texts: how often a
// model puts the right one first. No judge is needed, as what is right is
// known: a picture's own post, a text's own second half.
type SearchSet struct {
	Name      string
	Questions []string
	Right     []int // each question's answer, a place in Texts
	Texts     []string
}

// Short cuts a vector to its first dims values and puts each in 8 bits, by
// the vector's own largest value: cosine similarity needs no scale kept.
func Short(v []float32, dims int) []int8 {
	v = v[:min(dims, len(v))]
	var top float64
	for _, x := range v {
		top = max(top, math.Abs(float64(x)))
	}
	out := make([]int8, len(v))
	if top == 0 {
		return out
	}
	for i, x := range v {
		out[i] = int8(math.Round(float64(x) / top * 127))
	}
	return out
}

// Places gives, for each question, where its right answer comes among all
// the texts (1: first), nearest first.
func Places(questions, texts [][]int8, right []int) []int {
	length := func(v []int8) float64 {
		var s int64
		for _, x := range v {
			s += int64(x) * int64(x)
		}
		return math.Sqrt(float64(s))
	}
	lengths := make([]float64, len(texts))
	for i, t := range texts {
		lengths[i] = length(t)
	}
	near := func(q []int8, i int) float64 {
		t := texts[i]
		var s int32
		for k, x := range q {
			s += int32(x) * int32(t[k])
		}
		if lengths[i] == 0 {
			return -1
		}
		return float64(s) / lengths[i] // the question's own length is the same for every text
	}
	out := make([]int, len(questions))
	for i, q := range questions {
		want := near(q, right[i])
		place := 1
		for k := range texts {
			if k != right[i] && near(q, k) >= want {
				place++
			}
		}
		out[i] = place
	}
	return out
}

// Within says how many in 100 of the places are at most n.
func Within(places []int, n int) float64 {
	if len(places) == 0 {
		return 0
	}
	hits := 0
	for _, p := range places {
		if p <= n {
			hits++
		}
	}
	return 100 * float64(hits) / float64(len(places))
}

// FirstMore says by how many points b puts the right answer first more often
// than a, on the same questions, with its 95% range (drawn 2,000 times from
// the questions).
func FirstMore(a, b []int) (points float64, ci [2]float64) {
	if len(a) == 0 {
		return 0, ci
	}
	diff := make([]int, len(a))
	sum := 0
	for i := range a {
		if b[i] == 1 {
			diff[i]++
		}
		if a[i] == 1 {
			diff[i]--
		}
		sum += diff[i]
	}
	n := float64(len(a))
	r := rand.New(rand.NewPCG(42, 7))
	draws := make([]float64, 2000)
	for k := range draws {
		s := 0
		for range diff {
			s += diff[r.IntN(len(diff))]
		}
		draws[k] = 100 * float64(s) / n
	}
	sort.Float64s(draws)
	return 100 * float64(sum) / n, [2]float64{draws[50], draws[1949]}
}
