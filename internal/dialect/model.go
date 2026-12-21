package dialect

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"strings"
	"unicode"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// The classifier is multinomial naive Bayes over character n-grams of the
// folded Arabic text. N-grams are kept as hashes folded into 2^Bits
// buckets, never as text, and only buckets seen in at least MinDF
// different texts, so no name, number or rare word is kept in the model;
// the buckets also bound the trainer's memory however much text it reads.

// DefaultBits gives 2^22 buckets: training needs about 120 MB.
const DefaultBits = 22

// letters gives a text's Arabic letters, folded as for matching, with
// each word padded with "_".
func letters(text string) []rune {
	norm := textnorm.Normalize(clean(text))
	var b strings.Builder
	b.WriteByte('_')
	last := '_'
	for _, r := range norm {
		switch {
		case unicode.Is(unicode.Arabic, r) && unicode.IsLetter(r):
			b.WriteRune(r)
			last = r
		case last != '_':
			b.WriteByte('_')
			last = '_'
		}
	}
	if last != '_' {
		b.WriteByte('_')
	}
	rs := []rune(b.String())
	if len(rs) < 3 { // "_" alone, or one letter
		return nil
	}
	return rs
}

// grams gives a text's n-grams (1 to maxN letters of letters()) folded
// into 2^bits buckets, and how often each bucket occurs.
func grams(text string, maxN, bits int) map[uint32]int {
	rs := letters(text)
	if rs == nil {
		return nil
	}
	mask := uint32(1)<<uint(bits) - 1 // #nosec G115 -- bits is 8 to 26
	out := map[uint32]int{}
	h := fnv.New32a()
	for n := 1; n <= maxN; n++ {
		for i := 0; i+n <= len(rs); i++ {
			g := rs[i : i+n]
			if n == 1 && g[0] == '_' {
				continue
			}
			h.Reset()
			_, _ = h.Write([]byte{byte(n)})
			_, _ = h.Write([]byte(string(g)))
			v := h.Sum32()
			out[(v^v>>uint(bits))&mask]++ // #nosec G115 -- bits is 8 to 26
		}
	}
	return out
}

// Trainer counts the n-grams of labelled texts.
type Trainer struct {
	MaxN, MinDF, Bits int
	counts            []uint32 // bucket*len(Dialects) + class
	df                []uint32 // texts with the bucket
	docs              []int
	index             map[string]int
}

// NewTrainer starts a trainer for 1- to maxN-letter n-grams in 2^bits
// buckets, a bucket kept when seen in at least minDF texts.
func NewTrainer(maxN, minDF, bits int) (*Trainer, error) {
	if maxN < 1 || maxN > 6 || minDF < 1 || bits < 8 || bits > 26 {
		return nil, fmt.Errorf("dialect: n-grams of 1 to 6 letters, min_df 1 or more and 8 to 26 bits (got %d, %d, %d)", maxN, minDF, bits)
	}
	idx := map[string]int{}
	for i, c := range Dialects {
		idx[c] = i
	}
	return &Trainer{MaxN: maxN, MinDF: minDF, Bits: bits, counts: make([]uint32, (1<<bits)*len(Dialects)),
		df: make([]uint32, 1<<bits), docs: make([]int, len(Dialects)), index: idx}, nil
}

// Add counts one text with its dialect; false when the dialect isn't one
// of Dialects or the text has no Arabic letters.
func (t *Trainer) Add(text, dialect string) bool {
	c, ok := t.index[dialect]
	if !ok {
		return false
	}
	gs := grams(text, t.MaxN, t.Bits)
	if len(gs) == 0 {
		return false
	}
	t.docs[c]++
	for g, n := range gs {
		t.counts[int(g)*len(Dialects)+c] += uint32(n) // #nosec G115 -- a count within one text
		t.df[g]++
	}
	return true
}

// Docs gives how many texts were counted for each dialect.
func (t *Trainer) Docs() map[string]int {
	out := map[string]int{}
	for i, c := range Dialects {
		if t.docs[i] > 0 {
			out[c] = t.docs[i]
		}
	}
	return out
}

// Model is a trained classifier.
type Model struct {
	Classes     []string
	MaxN        int
	MinDF       int
	Bits        int
	Temperature float64
	prior       []float32
	// The kept n-gram buckets in order, and for each its classes' log
	// P(bucket | class), len(Classes) to a bucket: about 28 bytes a bucket
	// for six classes, so a model of 2^22 buckets stays under 128 MiB.
	keys []uint32
	rows []float32
}

// Features gives how many n-gram buckets the model keeps.
func (m *Model) Features() int { return len(m.keys) }

// Bytes gives the memory the model's buckets take.
func (m *Model) Bytes() int { return 4 * (len(m.keys) + len(m.rows)) }

// row gives a bucket's log probabilities, by binary search.
func (m *Model) row(g uint32) ([]float32, bool) {
	lo, hi := 0, len(m.keys)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if m.keys[mid] < g {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo == len(m.keys) || m.keys[lo] != g {
		return nil, false
	}
	c := len(m.Classes)
	return m.rows[lo*c : lo*c+c], true
}

// Model builds the classifier from what was counted: the dialects with at
// least one text, and the n-grams seen in at least MinDF texts.
func (t *Trainer) Model() (*Model, error) {
	var keep []int
	total := 0
	for i, n := range t.docs {
		if n > 0 {
			keep = append(keep, i)
			total += n
		}
	}
	if len(keep) < 2 {
		return nil, errors.New("dialect: fewer than two dialects to tell apart")
	}
	m := &Model{MaxN: t.MaxN, MinDF: t.MinDF, Bits: t.Bits, Temperature: 1}
	for _, i := range keep {
		m.Classes = append(m.Classes, Dialects[i])
		m.prior = append(m.prior, float32(math.Log(float64(t.docs[i])/float64(total))))
	}
	sums := make([]float64, len(keep))
	var kept []uint32
	for g, df := range t.df {
		if int(df) < t.MinDF {
			continue
		}
		kept = append(kept, uint32(g)) // #nosec G115 -- under 2^26
		for k, i := range keep {
			sums[k] += float64(t.counts[g*len(Dialects)+i])
		}
	}
	if len(kept) == 0 {
		return nil, fmt.Errorf("dialect: no n-gram in %d or more texts", t.MinDF)
	}
	const alpha = 0.5
	v := float64(len(kept))
	m.keys = kept // in order: t.df is walked by bucket
	m.rows = make([]float32, 0, len(kept)*len(keep))
	for _, g := range kept {
		for k, i := range keep {
			m.rows = append(m.rows, float32(math.Log((float64(t.counts[int(g)*len(Dialects)+i])+alpha)/(sums[k]+alpha*v))))
		}
	}
	return m, nil
}

// scores gives each class's log score per known n-gram (so long and short
// texts compare), or false when none of the text's n-grams is known.
func (m *Model) scores(text string) ([]float64, bool) {
	s := make([]float64, len(m.Classes))
	for k := range s {
		s[k] = float64(m.prior[k])
	}
	known := 0
	for g, n := range grams(text, m.MaxN, m.Bits) {
		row, ok := m.row(g)
		if !ok {
			continue
		}
		known += n
		for k, lp := range row {
			s[k] += float64(n) * float64(lp)
		}
	}
	if known == 0 {
		return nil, false
	}
	for k := range s {
		s[k] /= float64(known)
	}
	return s, true
}

func softmax(s []float64, temp float64) []float64 {
	mx := math.Inf(-1)
	for _, v := range s {
		mx = math.Max(mx, v*temp)
	}
	p := make([]float64, len(s))
	sum := 0.0
	for k, v := range s {
		p[k] = math.Exp(v*temp - mx)
		sum += p[k]
	}
	for k := range p {
		p[k] /= sum
	}
	return p
}

// Predict gives a text's most likely dialect and its probability; false
// when the text has no n-gram the model knows.
func (m *Model) Predict(text string) (string, float64, bool) {
	s, ok := m.scores(text)
	if !ok {
		return "", 0, false
	}
	p := softmax(s, m.Temperature)
	best := 0
	for k := range p {
		if p[k] > p[best] {
			best = k
		}
	}
	return m.Classes[best], p[best], true
}

// Example is a labelled text.
type Example struct {
	Text, Dialect string
}

// temperatures are those Calibrate tries.
var temperatures = []float64{1, 2, 5, 10, 20, 50, 100, 200, 500}

// Calibrate sets the temperature that gives the held-out texts' dialects
// the highest likelihood, so a probability of 0.9 means about nine in ten
// right (against the AI's labels).
func (m *Model) Calibrate(held []Example) {
	type sc struct {
		s    []float64
		want int
	}
	var all []sc
	idx := map[string]int{}
	for k, c := range m.Classes {
		idx[c] = k
	}
	for _, e := range held {
		k, ok := idx[e.Dialect]
		if !ok {
			continue
		}
		if s, ok := m.scores(e.Text); ok {
			all = append(all, sc{s, k})
		}
	}
	if len(all) == 0 {
		return
	}
	best, bestLoss := m.Temperature, math.Inf(1)
	for _, t := range temperatures {
		loss := 0.0
		for _, x := range all {
			loss -= math.Log(math.Max(softmax(x.s, t)[x.want], 1e-12))
		}
		if loss < bestLoss {
			best, bestLoss = t, loss
		}
	}
	m.Temperature = best
}

// ClassEval is one dialect's held-out counts.
type ClassEval struct {
	Class     string `json:"class"`
	Support   int    `json:"support"`   // held-out texts the AI gave this dialect
	Predicted int    `json:"predicted"` // texts the model gave it
	Correct   int    `json:"correct"`
}

// ThresholdEval is how many texts get a dialect at a minimum probability,
// and how many of those agree with the AI.
type ThresholdEval struct {
	MinConfidence float64 `json:"min_confidence"`
	Coverage      float64 `json:"coverage"`
	Accuracy      float64 `json:"accuracy"`
}

// Evaluation is the model's agreement with the AI's labels on texts it
// wasn't trained on. Counts only.
type Evaluation struct {
	Items      int             `json:"items"`
	Unknown    int             `json:"unknown"` // texts with no n-gram the model knows
	Correct    int             `json:"correct"`
	Accuracy   float64         `json:"accuracy"`
	Classes    []ClassEval     `json:"classes"`
	Thresholds []ThresholdEval `json:"thresholds"`
}

// Evaluate measures the model on held-out texts.
func (m *Model) Evaluate(held []Example) Evaluation {
	var ev Evaluation
	idx := map[string]int{}
	for k, c := range m.Classes {
		idx[c] = k
		ev.Classes = append(ev.Classes, ClassEval{Class: c})
	}
	ths := []float64{0, 0.5, 0.6, 0.7, 0.8, 0.9, 0.95}
	covered := make([]int, len(ths))
	right := make([]int, len(ths))
	for _, e := range held {
		want, ok := idx[e.Dialect]
		if !ok {
			continue
		}
		ev.Items++
		ev.Classes[want].Support++
		got, p, ok := m.Predict(e.Text)
		if !ok {
			ev.Unknown++
			continue
		}
		g := idx[got]
		ev.Classes[g].Predicted++
		if g == want {
			ev.Correct++
			ev.Classes[g].Correct++
		}
		for i, th := range ths {
			if p >= th {
				covered[i]++
				if g == want {
					right[i]++
				}
			}
		}
	}
	if ev.Items > 0 {
		ev.Accuracy = float64(ev.Correct) / float64(ev.Items)
	}
	for i, th := range ths {
		te := ThresholdEval{MinConfidence: th}
		if ev.Items > 0 {
			te.Coverage = float64(covered[i]) / float64(ev.Items)
		}
		if covered[i] > 0 {
			te.Accuracy = float64(right[i]) / float64(covered[i])
		}
		ev.Thresholds = append(ev.Thresholds, te)
	}
	return ev
}

// modelHeader is the encoded model's first part.
type modelHeader struct {
	Version     int       `json:"version"`
	Classes     []string  `json:"classes"`
	MaxN        int       `json:"max_n"`
	MinDF       int       `json:"min_df"`
	Bits        int       `json:"bits"`
	Temperature float64   `json:"temperature"`
	Prior       []float32 `json:"prior"`
	Features    int       `json:"features"`
}

// Encode writes the model: a JSON header's length and the header, then
// each n-gram's hash and its classes' log probabilities, by hash.
func (m *Model) Encode() ([]byte, error) {
	h, err := json.Marshal(modelHeader{Version: 1, Classes: m.Classes, MaxN: m.MaxN, MinDF: m.MinDF, Bits: m.Bits,
		Temperature: m.Temperature, Prior: m.prior, Features: len(m.keys)})
	if err != nil {
		return nil, err
	}
	c := len(m.Classes)
	var b bytes.Buffer
	b.Grow(4 + len(h) + len(m.keys)*(4+4*c))
	_ = binary.Write(&b, binary.LittleEndian, uint32(len(h))) // #nosec G115 -- a small header
	b.Write(h)
	for i, g := range m.keys {
		_ = binary.Write(&b, binary.LittleEndian, g)
		_ = binary.Write(&b, binary.LittleEndian, m.rows[i*c:i*c+c])
	}
	return b.Bytes(), nil
}

// Decode reads a model Encode wrote.
func Decode(data []byte) (*Model, error) {
	r := bytes.NewReader(data)
	var n uint32
	if err := binary.Read(r, binary.LittleEndian, &n); err != nil || int(n) > r.Len() {
		return nil, errors.New("dialect: model header unreadable")
	}
	hb := make([]byte, n)
	if _, err := r.Read(hb); err != nil {
		return nil, err
	}
	var h modelHeader
	if err := json.Unmarshal(hb, &h); err != nil {
		return nil, fmt.Errorf("dialect: model header: %w", err)
	}
	c := len(h.Classes)
	if h.Version != 1 || c < 2 || len(h.Prior) != c || h.MaxN < 1 || h.Bits < 8 || h.Bits > 26 || h.Features < 0 ||
		r.Len() != h.Features*(4+4*c) {
		return nil, errors.New("dialect: model doesn't match its header")
	}
	m := &Model{Classes: h.Classes, MaxN: h.MaxN, MinDF: h.MinDF, Bits: h.Bits, Temperature: h.Temperature, prior: h.Prior,
		keys: make([]uint32, h.Features), rows: make([]float32, h.Features*c)}
	// Read straight from the bytes: binary.Read would allocate per bucket.
	rest := data[len(data)-r.Len():]
	step := 4 + 4*c
	for i := range m.keys {
		at := rest[i*step:]
		g := binary.LittleEndian.Uint32(at)
		if i > 0 && g <= m.keys[i-1] {
			return nil, errors.New("dialect: model buckets out of order")
		}
		m.keys[i] = g
		for k := 0; k < c; k++ {
			m.rows[i*c+k] = math.Float32frombits(binary.LittleEndian.Uint32(at[4+4*k:]))
		}
	}
	return m, nil
}
