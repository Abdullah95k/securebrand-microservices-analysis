package dialect

import (
	"hash/fnv"
)

// Set is which part of a training run a labelled text goes to.
type Set int

// The sets: about 90% of texts train the model, 5% set its temperature and
// 5% measure it.
const (
	SetTrain Set = iota
	SetCalibrate
	SetTest
)

// SetOf puts an item in a set by its ID's hash, so the same item always
// lands in the same set from one run to the next.
func SetOf(id string) Set {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	switch h.Sum32() % 20 {
	case 0:
		return SetCalibrate
	case 1:
		return SetTest
	}
	return SetTrain
}

// RunCounts is what a training run took in. Counts only.
type RunCounts struct {
	Train      map[string]int `json:"train"` // texts per dialect
	Calibrate  int            `json:"calibrate"`
	Test       int            `json:"test"`
	Duplicates int            `json:"duplicates"` // the same letters as an earlier text
	NoLetters  int            `json:"no_letters"` // no Arabic word, or a dialect not in Dialects
}

// Run trains a model from labelled texts given one at a time: each text's
// set comes from its item's ID, and a text with the same letters as an
// earlier one is dropped (copied comments would count twice, and could
// land in both the training and test sets).
type Run struct {
	tr          *Trainer
	seen        map[uint64]struct{}
	calib, test []Example
	counts      RunCounts
}

// NewRun starts a training run; see NewTrainer.
func NewRun(maxN, minDF, bits int) (*Run, error) {
	tr, err := NewTrainer(maxN, minDF, bits)
	if err != nil {
		return nil, err
	}
	return &Run{tr: tr, seen: map[uint64]struct{}{}}, nil
}

// Add takes one item's text and the dialect the AI gave it.
func (r *Run) Add(id, text, dialect string) {
	if _, ok := r.tr.index[dialect]; !ok {
		r.counts.NoLetters++
		return
	}
	rs := letters(text)
	if rs == nil {
		r.counts.NoLetters++
		return
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(string(rs)))
	k := h.Sum64()
	if _, dup := r.seen[k]; dup {
		r.counts.Duplicates++
		return
	}
	r.seen[k] = struct{}{}
	switch SetOf(id) {
	case SetCalibrate:
		r.calib = append(r.calib, Example{Text: text, Dialect: dialect})
		r.counts.Calibrate++
	case SetTest:
		r.test = append(r.test, Example{Text: text, Dialect: dialect})
		r.counts.Test++
	default:
		r.tr.Add(text, dialect)
	}
}

// Counts gives what the run took in so far.
func (r *Run) Counts() RunCounts {
	c := r.counts
	c.Train = r.tr.Docs()
	return c
}

// Finish builds the model, sets its temperature on the calibration set and
// measures it on the test set, against the AI's labels.
func (r *Run) Finish() (*Model, Evaluation, error) {
	m, err := r.tr.Model()
	if err != nil {
		return nil, Evaluation{}, err
	}
	m.Calibrate(r.calib)
	return m, m.Evaluate(r.test), nil
}
