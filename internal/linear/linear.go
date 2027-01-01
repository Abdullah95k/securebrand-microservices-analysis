// Package linear is the plainest classifier there is: for each label one
// weight per value of a text's vector, and the label with the highest sum
// wins (multinomial logistic regression). It learns in seconds on one
// processor, and reading a text takes as good as nothing.
package linear

import (
	"fmt"
	"math"
	"math/rand/v2"
)

// Model tells labels apart by a text's vector.
type Model struct {
	labels int
	mean   []float64 // of the texts it learnt from
	scale  float64
	w      [][]float64 // by label: a weight per value, then the label's own
}

const (
	rounds = 30
	batch  = 64
	pace   = 0.01 // the first step's size; it falls to nothing
)

// Learn makes a model from vectors and their labels (0 to labels-1). hold
// keeps the weights small, so that it learns less by heart. A rare label
// counts for more, so that it isn't simply never given. The same input gives
// the same model.
func Learn(x [][]float32, y []int, labels int, hold float64) (*Model, error) {
	if len(x) == 0 || len(x) != len(y) {
		return nil, fmt.Errorf("%d vectors, %d labels", len(x), len(y))
	}
	dims := len(x[0])
	count := make([]int, labels)
	for i := range x {
		if len(x[i]) != dims || y[i] < 0 || y[i] >= labels {
			return nil, fmt.Errorf("vector %d has %d values (the first %d) and label %d of %d", i, len(x[i]), dims, y[i], labels)
		}
		count[y[i]]++
	}
	heavy := make([]float64, labels)
	for k, n := range count {
		if n == 0 {
			return nil, fmt.Errorf("no text with label %d", k)
		}
		heavy[k] = float64(len(x)) / float64(labels*n)
	}
	m := &Model{labels: labels, mean: make([]float64, dims), w: make([][]float64, labels)}
	// The middle taken away and all values of about one size: then one pace
	// fits all weights.
	for _, v := range x {
		for j, a := range v {
			m.mean[j] += float64(a) / float64(len(x))
		}
	}
	var off float64
	for _, v := range x {
		for j, a := range v {
			d := float64(a) - m.mean[j]
			off += d * d
		}
	}
	if off == 0 {
		return nil, fmt.Errorf("all %d vectors are the same", len(x))
	}
	m.scale = 1 / math.Sqrt(off/float64(len(x)*dims))
	rows := make([][]float64, len(x))
	for i, v := range x {
		rows[i] = m.row(v)
	}

	// Adam, with the steps falling to nothing.
	first, second, slope := make([][]float64, labels), make([][]float64, labels), make([][]float64, labels)
	for k := range labels {
		m.w[k], first[k], second[k], slope[k] = make([]float64, dims+1), make([]float64, dims+1), make([]float64, dims+1), make([]float64, dims+1)
	}
	order := make([]int, len(x))
	for i := range order {
		order[i] = i
	}
	chance := rand.New(rand.NewPCG(1, 1)) //nolint:gosec // an order, no secret
	steps := rounds * ((len(x) + batch - 1) / batch)
	p := make([]float64, labels)
	b1, b2 := 1.0, 1.0
	step := 0
	for range rounds {
		chance.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
		for from := 0; from < len(order); from += batch {
			part := order[from:min(from+batch, len(order))]
			for k := range slope {
				clear(slope[k])
			}
			for _, i := range part {
				m.chances(rows[i], p)
				for k := range p {
					miss := p[k]
					if k == y[i] {
						miss--
					}
					miss *= heavy[y[i]] / float64(len(part))
					for j, a := range rows[i] {
						slope[k][j] += miss * a
					}
				}
			}
			at := pace * (1 - float64(step)/float64(steps))
			step++
			b1, b2 = b1*0.9, b2*0.999
			for k := range slope {
				for j, g := range slope[k] {
					if j < dims { // not the label's own weight
						g += hold * m.w[k][j]
					}
					first[k][j] = 0.9*first[k][j] + 0.1*g
					second[k][j] = 0.999*second[k][j] + 0.001*g*g
					m.w[k][j] -= at * (first[k][j] / (1 - b1)) / (math.Sqrt(second[k][j]/(1-b2)) + 1e-8)
				}
			}
		}
	}
	return m, nil
}

// Read gives a vector's label and how sure that is, 0 to 1.
func (m *Model) Read(v []float32) (label int, sure float64) {
	p := make([]float64, m.labels)
	if len(v) != len(m.mean) {
		return 0, 0
	}
	m.chances(m.row(v), p)
	for k, a := range p {
		if a > sure {
			label, sure = k, a
		}
	}
	return label, sure
}

// row is a vector as the weights want it, and a 1 for the label's own.
func (m *Model) row(v []float32) []float64 {
	out := make([]float64, len(v)+1)
	for j, a := range v {
		out[j] = (float64(a) - m.mean[j]) * m.scale
	}
	out[len(v)] = 1
	return out
}

// chances fills p with each label's share.
func (m *Model) chances(row, p []float64) {
	most := math.Inf(-1)
	for k, w := range m.w {
		p[k] = 0
		for j, a := range row {
			p[k] += a * w[j]
		}
		most = max(most, p[k])
	}
	var sum float64
	for k := range p {
		p[k] = math.Exp(p[k] - most)
		sum += p[k]
	}
	for k := range p {
		p[k] /= sum
	}
}

// Score is how many texts of each label are found, and how many called so
// are right: of 100.
type Score struct {
	Found, Right []float64
	Texts        int
}

// Mean is the average of the labels found, so that a rare one counts as much
// as the others.
func (s Score) Mean() float64 {
	var sum float64
	for _, f := range s.Found {
		sum += f
	}
	return sum / float64(len(s.Found))
}

// Test reads vectors whose labels are known.
func (m *Model) Test(x [][]float32, y []int) Score {
	hit, of, called := make([]float64, m.labels), make([]float64, m.labels), make([]float64, m.labels)
	for i, v := range x {
		k, _ := m.Read(v)
		of[y[i]]++
		called[k]++
		if k == y[i] {
			hit[k]++
		}
	}
	s := Score{Found: make([]float64, m.labels), Right: make([]float64, m.labels), Texts: len(x)}
	for k := range hit {
		s.Found[k], s.Right[k] = 100*hit[k]/max(1, of[k]), 100*hit[k]/max(1, called[k])
	}
	return s
}

// holds are tried one after the other.
var holds = []float64{0.0003, 0.003, 0.03, 0.3}

// LearnBest keeps one text in five back to find the hold that reads those
// best, then learns from all with it.
func LearnBest(x [][]float32, y []int, labels int) (*Model, float64, error) {
	var lx, tx [][]float32
	var ly, ty []int
	for i := range x {
		if i%5 == 4 {
			tx, ty = append(tx, x[i]), append(ty, y[i])
		} else {
			lx, ly = append(lx, x[i]), append(ly, y[i])
		}
	}
	best, most := 0.0, -1.0
	for _, h := range holds {
		m, err := Learn(lx, ly, labels, h)
		if err != nil {
			return nil, 0, err
		}
		if s := m.Test(tx, ty).Mean(); s > most {
			best, most = h, s
		}
	}
	m, err := Learn(x, y, labels, best)
	return m, best, err
}
