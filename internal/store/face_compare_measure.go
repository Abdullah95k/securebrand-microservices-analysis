package store

import (
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"sort"
)

// The measurement of the face models (D-133). A model gives two faces a
// likeness; a line says from where two faces are one person. Models can't
// be compared at the same line (each has its own scale), only at the same
// share of mistakes: the line above which 1 in 1,000, 10,000 or 100,000
// pairs of different people are. The better model finds more of the pairs
// that are one person above its line.
//
// Different people come from two places:
//   - accounts: two accounts' profile pictures. Nearly always two people,
//     and enough pairs for the rarest mistakes.
//   - pictures: two faces of one picture. The harder pairs, but collages
//     and posters of one person are among them (0.14% of the pairs were
//     0.62 alike on 26 Dec), so they can't carry the rarest mistakes.
//
// Among both are pairs of one person: many accounts show the same public
// figure (on 26 Dec one group held 247 faces of 248 accounts), enough to be
// most of the "mistakes" at 1 in 100,000. A pair that every model takes for
// one person, each above its own line for 1 in 10,000, is left out for all
// of them alike. A mistake they all make goes with it, so the shares are
// good for comparing the models, and a little too kind to each. A model that
// finds next to nothing never agrees, and then those pairs count as the
// others' mistakes: it has to be left out (--without). On 26 Dec one such
// model left 43 of 36 million pairs to be taken out.
//
// One person comes from three places, each with its own figures:
//   - by eye: people picked by a person looking at pictures.
//   - pages: a page's profile picture and pictures of its posts of different
//     days, each with one face. No model chose them, but a page shows other
//     people too: they say which model finds more, not how much it finds.
//   - names: the people our team named. Today's model put most of their
//     faces together, so another one can hardly do better on them.
//
// Copies of one photo (0.9 alike by the live vectors) count nowhere: any
// model finds those.
//
// The lines are set on one half of the faces and checked on the other.

// FaceCompareRates are the shares of mistakes the models are compared at.
var FaceCompareRates = [3]float64{1e-3, 1e-4, 1e-5}

// FaceCompareSides are the size classes' upper ends: the shorter side of
// the smaller face, in pixels.
var FaceCompareSides = [3]float32{80, 160, float32(math.Inf(1))}

const (
	// comparePairsOver: a share of mistakes is measured when at least this
	// many pairs are expected above its line.
	comparePairsOver = 10
	// comparePeople: fewer people than this give no range.
	comparePeople = 5
	compareDraws  = 2000
	compareCopies = 0.9 // as faceCopies
	// compareAgreed: a pair above every model's line for this share of
	// mistakes is one person.
	compareAgreed = 1e-4
	likeBins      = 40_000
)

// FaceComparison is the comparison's result: counts and shares only.
type FaceComparison struct {
	Sample                    string
	Chosen, Unreadable, Faces int
	// Pairs, without copies. SetOn and CheckedOn: the two halves.
	Accounts, Pictures struct{ SetOn, CheckedOn int64 }
	Copies             int // pairs left out as copies of one photo
	// Agreed: pairs left out as every model takes them for one person, of
	// accounts and of one picture.
	Agreed [2]int
	Same   [3]FaceSamePerson // by SameByEye, SameByPage, SameByName
	Models []FaceModelResult
}

// Where the pairs of one person come from.
const (
	SameByEye = iota
	SameByPage
	SameByName
)

// FaceSamePerson counts the pairs of one person from one place.
type FaceSamePerson struct {
	People, Pairs int // people (or pages) with a pair, and their pairs
	BySide        [3]int
}

// FaceModelResult is one model's.
type FaceModelResult struct {
	Model  string
	Dims   int
	Millis float64 // the middle face
	// AsLive: how alike the model's vectors are to the stored ones, the
	// middle face: 1 when today's model gives the same again from the
	// stored crop. 0 for a model of another length.
	AsLive float64
	// ByAccounts and ByPictures: at the lines set on either kind of pairs,
	// for each of FaceCompareRates.
	ByAccounts, ByPictures [3]FaceModelLine
	Groups                 FaceModelGroups
}

// FaceModelLine is what a model does at one share of mistakes.
type FaceModelLine struct {
	Enough  bool // enough pairs to set and check this share
	Line    float32
	Checked float64 // the share of mistakes on the other half
	// InPicture: the share of all the pairs in one picture above the line.
	InPicture float64
	Same      [3]FaceModelFound // by SameByEye, SameByPage, SameByName
}

// FaceModelFound is what a model finds of one person's pairs above a line.
type FaceModelFound struct {
	// Found: the share of the pairs, each person counting the same; Low and
	// High its range (95 in 100) if other people had been picked. More: how
	// much more than today's model, with its range.
	Found, Low, High        float64
	More, MoreLow, MoreHigh float64
	Ranged                  bool // enough people for the ranges
	BySide                  [3]float64
}

// FaceModelGroups is what the live grouping rules make of the sample with
// the model's vectors, at lines as strict as today's.
type FaceModelGroups struct {
	Join, JoinOne, JoinMean float32
	// Groups in all; of two faces or more, and the faces in those.
	Groups, Shared, InShared, Largest int
	// SamePicture: faces kept out of a group for another face of their
	// picture (almost always a wrong likeness).
	SamePicture int
	// Of the people given by eye: how many groups one is spread over, on
	// average; those over at most three; groups holding two of them.
	Spread    float64
	UpToThree int
	Mixed     int
}

type compareFace struct {
	id      int64
	who     [3]int // a number for its person or page, by SameBy…; 0: none
	account bool
	half    int
	side    float32
	picture string // its file and frame
	live    []float32
}

// known says whether two faces are one person's by eye or by name.
func (f compareFace) known(o compareFace) bool {
	return f.who[SameByEye] != 0 && f.who[SameByEye] == o.who[SameByEye] || f.who[SameByName] != 0 && f.who[SameByName] == o.who[SameByName]
}

type facePair struct {
	a, b, person, side int
}

type faceMeasure struct {
	faces   []compareFace
	p       FaceMatchParams
	halves  [2][]int // the accounts' faces
	picture [2][]facePair
	// out: the accounts' pairs left out: copies, and then those every model
	// agrees on.
	out    [2][]facePair
	same   [3][]facePair
	count  [3]FaceSamePerson
	copies int
	models []*faceModel
}

type faceModel struct {
	r                 FaceModelResult
	vec               [][]float32
	accounts, picture [2]likeHist
	shares            [2][3][3][]float64 // by kind of line, share of mistakes, SameBy…, person
}

func newFaceMeasure(faces []compareFace, p FaceMatchParams) *faceMeasure {
	m := &faceMeasure{faces: faces, p: p}
	pictures := map[string][]int{}
	for i, f := range faces {
		// A known person can be on several accounts' pictures.
		if f.account && f.who[SameByEye] == 0 && f.who[SameByName] == 0 {
			m.halves[f.half] = append(m.halves[f.half], i)
		}
		pictures[f.picture] = append(pictures[f.picture], i)
	}
	isCopy := func(a, b int) bool { return likeness(faces[a].live, faces[b].live) >= compareCopies }
	for h, idx := range m.halves {
		for n, a := range idx {
			for _, b := range idx[n+1:] {
				if isCopy(a, b) {
					m.out[h] = append(m.out[h], facePair{a: a, b: b})
				}
			}
		}
		m.copies += len(m.out[h])
	}
	for _, idx := range pictures {
		for n, a := range idx {
			for _, b := range idx[n+1:] {
				switch {
				case faces[a].known(faces[b]):
				case isCopy(a, b):
					m.copies++
				default:
					m.picture[faces[a].half] = append(m.picture[faces[a].half], facePair{a: a, b: b})
				}
			}
		}
	}
	for by := range m.same {
		people := map[int][]int{}
		for i, f := range faces {
			if f.who[by] != 0 {
				people[f.who[by]] = append(people[f.who[by]], i)
			}
		}
		c := &m.count[by]
		for _, person := range slices.Sorted(maps.Keys(people)) {
			before, idx := len(m.same[by]), people[person]
			for n, a := range idx {
				for _, b := range idx[n+1:] {
					if faces[a].picture == faces[b].picture {
						continue
					}
					if isCopy(a, b) {
						m.copies++
						continue
					}
					side := slices.IndexFunc(FaceCompareSides[:], func(s float32) bool { return min(faces[a].side, faces[b].side) < s })
					m.same[by] = append(m.same[by], facePair{a: a, b: b, person: c.People, side: side})
					c.BySide[side]++
				}
			}
			if len(m.same[by]) > before {
				c.People++
			}
		}
		c.Pairs = len(m.same[by])
	}
	return m
}

// add takes a model's vectors; the first is today's.
func (m *faceMeasure) add(model string, vec [][]float32, ms []float32) error {
	f := &faceModel{vec: vec, r: FaceModelResult{Model: model, Millis: float64(median(ms))}}
	r := &f.r
	for i, v := range vec {
		if r.Dims == 0 {
			r.Dims = len(v)
		}
		if len(v) == 0 || len(v) != r.Dims {
			return fmt.Errorf("compare: %s has vectors of %d and of %d values", model, r.Dims, len(vec[i]))
		}
	}
	if len(vec) > 0 && len(m.faces[0].live) == r.Dims {
		as := make([]float32, len(vec))
		for i, v := range vec {
			as[i] = likeness(v, m.faces[i].live)
		}
		r.AsLive = float64(median(as))
	}
	for h, idx := range m.halves {
		for n, a := range idx {
			for _, b := range idx[n+1:] {
				f.accounts[h].add(likeness(vec[a], vec[b]), 1)
			}
		}
		for _, c := range m.out[h] {
			f.accounts[h].add(likeness(vec[c.a], vec[c.b]), -1)
		}
		for _, c := range m.picture[h] {
			f.picture[h].add(likeness(vec[c.a], vec[c.b]), 1)
		}
	}
	m.models = append(m.models, f)
	return nil
}

// agree leaves out the pairs that every model takes for one person, each
// above its own line for compareAgreed of the accounts' pairs.
func (m *faceMeasure) agree() (out [2]int) {
	lines := make([]float32, len(m.models))
	for i, f := range m.models {
		if float64(f.accounts[0].pairs)*compareAgreed < comparePairsOver-1e-9 {
			return out
		}
		lines[i] = f.accounts[0].line(compareAgreed)
	}
	all := func(a, b int) bool {
		for i, f := range m.models {
			if likeness(f.vec[a], f.vec[b]) < lines[i] {
				return false
			}
		}
		return true
	}
	for h, idx := range m.halves {
		gone := map[[2]int]bool{}
		for _, c := range m.out[h] {
			gone[[2]int{c.a, c.b}] = true
		}
		for n, a := range idx {
			for _, b := range idx[n+1:] {
				if all(a, b) && !gone[[2]int{a, b}] {
					m.out[h] = append(m.out[h], facePair{a: a, b: b})
					out[0]++
					for _, f := range m.models {
						f.accounts[h].add(likeness(f.vec[a], f.vec[b]), -1)
					}
				}
			}
		}
		m.picture[h] = slices.DeleteFunc(m.picture[h], func(c facePair) bool {
			if !all(c.a, c.b) {
				return false
			}
			out[1]++
			for _, f := range m.models {
				f.picture[h].add(likeness(f.vec[c.a], f.vec[c.b]), -1)
			}
			return true
		})
	}
	return out
}

// measure sets a model's lines, and what it finds above them.
func (m *faceMeasure) measure(f *faceModel) {
	var same [3][]float32
	for by, pairs := range m.same {
		same[by] = make([]float32, len(pairs))
		for i, c := range pairs {
			same[by][i] = likeness(f.vec[c.a], f.vec[c.b])
		}
	}
	for kind, set := range []struct {
		h   *[2]likeHist
		out *[3]FaceModelLine
	}{{&f.accounts, &f.r.ByAccounts}, {&f.picture, &f.r.ByPictures}} {
		for i, rate := range FaceCompareRates {
			l := &set.out[i]
			l.Enough = min(float64(set.h[0].pairs), float64(set.h[1].pairs))*rate >= comparePairsOver-1e-9
			if !l.Enough {
				continue
			}
			l.Line = set.h[0].line(rate)
			l.Checked = set.h[1].share(l.Line)
			l.InPicture = share(f.picture[0].over(l.Line)+f.picture[1].over(l.Line), f.picture[0].pairs+f.picture[1].pairs)
			for by := range same {
				if m.count[by].People == 0 {
					continue
				}
				f.shares[kind][i][by] = m.found(by, same[by], l.Line, -1)
				l.Same[by].Found = mean(f.shares[kind][i][by])
				for side := range l.Same[by].BySide {
					l.Same[by].BySide[side] = mean(m.found(by, same[by], l.Line, side))
				}
			}
		}
	}
	// The groups, at lines that let as many strangers through as today's.
	p, today := m.p, m.models[0]
	for _, l := range []*float32{&p.Join, &p.JoinOne, &p.JoinMean} {
		if f != today {
			*l = f.accounts[0].line(today.accounts[0].share(*l))
		}
	}
	f.r.Groups = m.groups(f.vec, p)
}

// found is the share of each person's pairs at the line or above, those of
// one size class (-1: all). A person with no such pair is NaN.
func (m *faceMeasure) found(by int, same []float32, line float32, side int) []float64 {
	n, over := make([]float64, m.count[by].People), make([]float64, m.count[by].People)
	for i, c := range m.same[by] {
		if side >= 0 && c.side != side {
			continue
		}
		n[c.person]++
		if same[i] >= line {
			over[c.person]++
		}
	}
	for i := range over {
		over[i] /= n[i] // 0/0 is NaN
	}
	return over
}

// finish measures the models beside each other, and adds the ranges: the
// same people drawn again and again.
func (m *faceMeasure) finish(out *FaceComparison) {
	out.Faces, out.Copies, out.Same = len(m.faces), m.copies, m.count
	out.Agreed = m.agree()
	for h, idx := range m.halves {
		n := int64(len(idx))
		n = n*(n-1)/2 - int64(len(m.out[h]))
		if h == 0 {
			out.Accounts.SetOn, out.Pictures.SetOn = n, int64(len(m.picture[h]))
		} else {
			out.Accounts.CheckedOn, out.Pictures.CheckedOn = n, int64(len(m.picture[h]))
		}
	}
	for _, f := range m.models {
		m.measure(f)
		for kind, lines := range []*[3]FaceModelLine{&f.r.ByAccounts, &f.r.ByPictures} {
			for r := range lines {
				for by := range lines[r].Same {
					if lines[r].Enough && m.count[by].People > 0 {
						lines[r].Same[by].rangeOf(f.shares[kind][r][by], m.models[0].shares[kind][r][by])
					}
				}
			}
		}
		out.Models = append(out.Models, f.r)
	}
}

// rangeOf adds how much more is found than today, and the ranges.
func (l *FaceModelFound) rangeOf(own, today []float64) {
	l.More = l.Found - mean(today)
	if len(own) < comparePeople {
		return
	}
	l.Ranged = true
	rnd := rand.New(rand.NewPCG(1, 2)) // #nosec G404 -- a repeatable draw, no secret
	got, more := make([]float64, compareDraws), make([]float64, compareDraws)
	for d := range got {
		for range own {
			x := rnd.IntN(len(own))
			got[d] += own[x]
			more[d] += own[x] - today[x]
		}
		got[d] /= float64(len(own))
		more[d] /= float64(len(own))
	}
	sort.Float64s(got)
	sort.Float64s(more)
	lo, hi := compareDraws*25/1000, compareDraws*975/1000-1
	l.Low, l.High, l.MoreLow, l.MoreHigh = got[lo], got[hi], more[lo], more[hi]
}

// groups puts the faces into groups one after another, as the matcher does
// (matchFace, chooseFaceGroup), in memory: every face against all before.
func (m *faceMeasure) groups(vec [][]float32, p FaceMatchParams) FaceModelGroups {
	type group struct {
		faces    int
		sum      []float32
		pictures map[string]bool
	}
	out := FaceModelGroups{Join: p.Join, JoinOne: p.JoinOne, JoinMean: p.JoinMean}
	var groups []*group // number g is groups[g-1]
	in := make([]int64, len(vec))
	for i, v := range vec {
		var nb []faceNeighbour // the nearest, best first
		for j := range i {
			s := likeness(v, vec[j])
			if s < p.Join && s < p.JoinOne || len(nb) == p.Neighbours && s <= nb[len(nb)-1].Sim {
				continue // chooseFaceGroup looks at none below its lines
			}
			at := sort.Search(len(nb), func(k int) bool { return nb[k].Sim < s })
			nb = slices.Insert(nb, at, faceNeighbour{Group: in[j], Sim: s})
			nb = nb[:min(len(nb), p.Neighbours)]
		}
		infos := map[int64]faceGroupInfo{}
		for _, n := range nb {
			g := groups[n.Group-1]
			k := float32(g.faces)
			infos[n.Group] = faceGroupInfo{Faces: g.faces, Mean: likeness(g.sum, v) / k, SamePicture: g.pictures[m.faces[i].picture],
				Copies: g.faces > 1 && (likeness(g.sum, g.sum)-k)/(k*(k-1)) >= compareCopies}
		}
		g, _, samePicture := chooseFaceGroup(nb, infos, p)
		if samePicture {
			out.SamePicture++
		}
		if g == 0 {
			groups = append(groups, &group{sum: make([]float32, len(v)), pictures: map[string]bool{}})
			g = int64(len(groups))
		}
		in[i] = g
		x := groups[g-1]
		x.faces++
		x.pictures[m.faces[i].picture] = true
		for k := range v {
			x.sum[k] += v[k]
		}
	}
	out.Groups = len(groups)
	for _, g := range groups {
		out.Largest = max(out.Largest, g.faces)
		if g.faces > 1 {
			out.Shared++
			out.InShared += g.faces
		}
	}
	spread, holds := map[int]map[int64]bool{}, map[int64]map[int]bool{}
	for i, f := range m.faces {
		if f.who[SameByEye] == 0 {
			continue
		}
		if spread[f.who[SameByEye]] == nil {
			spread[f.who[SameByEye]] = map[int64]bool{}
		}
		if holds[in[i]] == nil {
			holds[in[i]] = map[int]bool{}
		}
		spread[f.who[SameByEye]][in[i]], holds[in[i]][f.who[SameByEye]] = true, true
	}
	for _, g := range spread {
		out.Spread += float64(len(g)) / float64(len(spread))
		if len(g) <= 3 {
			out.UpToThree++
		}
	}
	for _, p := range holds {
		if len(p) > 1 {
			out.Mixed++
		}
	}
	return out
}

// likeness is the product of two vectors: the cosine similarity of
// normalised ones.
func likeness(a, b []float32) float32 {
	if len(a) != len(b) {
		return 0
	}
	var s0, s1, s2, s3 float32
	for len(a) >= 4 && len(b) >= 4 {
		s0 += a[0] * b[0]
		s1 += a[1] * b[1]
		s2 += a[2] * b[2]
		s3 += a[3] * b[3]
		a, b = a[4:], b[4:]
	}
	for i := range a {
		s0 += a[i] * b[i]
	}
	return s0 + s1 + s2 + s3
}

// likeHist counts pairs by likeness, in steps of 0.00005.
type likeHist struct {
	pairs int64
	n     []int64
}

// likeBin is a likeness's step. A line is the lower end of its step, as near
// as a float32 can say it: a hundredth of a step is let through.
func likeBin(s float32) int {
	return min(max(int(math.Floor((float64(s)+1)/2*likeBins+0.01)), 0), likeBins-1)
}

func (h *likeHist) add(s float32, n int64) {
	if h.n == nil {
		h.n = make([]int64, likeBins)
	}
	h.n[likeBin(s)] += n
	h.pairs += n
}

// over counts the pairs at the line or above.
func (h *likeHist) over(line float32) int64 {
	var n int64
	if h.n != nil {
		for _, c := range h.n[likeBin(line):] {
			n += c
		}
	}
	return n
}

func (h *likeHist) share(line float32) float64 { return share(h.over(line), h.pairs) }

// line is the lowest line with at most this share of the pairs at it or
// above.
func (h *likeHist) line(rate float64) float32 {
	var n int64
	i := likeBins
	for ; i > 0 && h.n != nil; i-- {
		if n += h.n[i-1]; float64(n) > rate*float64(h.pairs) {
			break
		}
	}
	return float32(float64(i)/likeBins*2 - 1)
}

func share(n, of int64) float64 {
	if of == 0 {
		return 0
	}
	return float64(n) / float64(of)
}

// mean leaves out the NaNs.
func mean(xs []float64) float64 {
	var sum, n float64
	for _, x := range xs {
		if !math.IsNaN(x) {
			sum += x
			n++
		}
	}
	if n == 0 {
		return 0
	}
	return sum / n
}
