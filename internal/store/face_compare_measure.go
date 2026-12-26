package store

import (
	"fmt"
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
//     and enough pairs for the rarest mistakes. Two accounts can show the
//     same public figure, so the true mistakes are a little fewer.
//   - pictures: two faces of one picture. The harder pairs, but collages
//     and posters of one person are among them (0.14% of the pairs were
//     0.62 alike on 26 Dec), so they can't carry the rarest mistakes.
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
	likeBins      = 40_000
)

// FaceComparison is the comparison's result: counts and shares only.
type FaceComparison struct {
	Sample                    string
	Chosen, Unreadable, Faces int
	// Pairs, without copies. SetOn and CheckedOn: the two halves.
	Accounts, Pictures struct{ SetOn, CheckedOn int64 }
	Copies             int // pairs left out as copies of one photo
	People, SamePerson int // people given by eye, and the pairs of their faces
	BySide             [3]int
	Models             []FaceModelResult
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
	// Found: the share of one person's pairs above the line, each person
	// counting the same; Low and High its range (95 in 100) if other people
	// had been picked. More: how much more than today's model, with its
	// range.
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
	person  int
	account bool
	half    int
	side    float32
	picture string // its file and frame
	live    []float32
}

type facePair struct {
	a, b, person, side int
}

type faceMeasure struct {
	faces   []compareFace
	p       FaceMatchParams
	halves  [2][]int // the accounts' faces
	copies  [2][]facePair
	picture [2][]facePair
	same    []facePair
	people  []int
	left    int
	bySide  [3]int
	shares  [][2][3][]float64 // by model, kind of line, share of mistakes, person
	models  []FaceModelResult
	live    [3]float64 // today's share of mistakes at join, join_one, join_mean
}

func newFaceMeasure(faces []compareFace, p FaceMatchParams) *faceMeasure {
	m := &faceMeasure{faces: faces, p: p}
	pictures, persons := map[string][]int{}, map[int][]int{}
	for i, f := range faces {
		if f.account && f.person == 0 {
			m.halves[f.half] = append(m.halves[f.half], i)
		}
		pictures[f.picture] = append(pictures[f.picture], i)
		if f.person != 0 {
			persons[f.person] = append(persons[f.person], i)
		}
	}
	isCopy := func(a, b int) bool { return likeness(faces[a].live, faces[b].live) >= compareCopies }
	for h, idx := range m.halves {
		for n, a := range idx {
			for _, b := range idx[n+1:] {
				if isCopy(a, b) {
					m.copies[h] = append(m.copies[h], facePair{a: a, b: b})
				}
			}
		}
		m.left += len(m.copies[h])
	}
	for _, idx := range pictures {
		for n, a := range idx {
			for _, b := range idx[n+1:] {
				switch {
				case faces[a].person != 0 && faces[a].person == faces[b].person:
				case isCopy(a, b):
					m.left++
				default:
					m.picture[faces[a].half] = append(m.picture[faces[a].half], facePair{a: a, b: b})
				}
			}
		}
	}
	for person := range persons {
		m.people = append(m.people, person)
	}
	sort.Ints(m.people)
	kept := m.people[:0]
	for _, person := range m.people {
		before := len(m.same)
		idx := persons[person]
		for n, a := range idx {
			for _, b := range idx[n+1:] {
				if faces[a].picture == faces[b].picture {
					continue
				}
				if isCopy(a, b) {
					m.left++
					continue
				}
				side := slices.IndexFunc(FaceCompareSides[:], func(s float32) bool { return min(faces[a].side, faces[b].side) < s })
				m.same = append(m.same, facePair{a: a, b: b, person: len(kept), side: side})
				m.bySide[side]++
			}
		}
		if len(m.same) > before {
			kept = append(kept, person)
		}
	}
	m.people = kept
	return m
}

// add measures a model; the first is today's.
func (m *faceMeasure) add(model string, vec [][]float32, ms []float32) error {
	r := FaceModelResult{Model: model, Millis: float64(median(ms))}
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
	var accounts, picture [2]likeHist
	for h, idx := range m.halves {
		for n, a := range idx {
			for _, b := range idx[n+1:] {
				accounts[h].add(likeness(vec[a], vec[b]), 1)
			}
		}
		for _, c := range m.copies[h] {
			accounts[h].add(likeness(vec[c.a], vec[c.b]), -1)
		}
		for _, c := range m.picture[h] {
			picture[h].add(likeness(vec[c.a], vec[c.b]), 1)
		}
	}
	same := make([]float32, len(m.same))
	for i, c := range m.same {
		same[i] = likeness(vec[c.a], vec[c.b])
	}
	var shares [2][3][]float64
	for kind, set := range []struct {
		h   *[2]likeHist
		out *[3]FaceModelLine
	}{{&accounts, &r.ByAccounts}, {&picture, &r.ByPictures}} {
		for i, rate := range FaceCompareRates {
			l := &set.out[i]
			l.Enough = min(float64(set.h[0].pairs), float64(set.h[1].pairs))*rate >= comparePairsOver-1e-9
			if !l.Enough {
				continue
			}
			l.Line = set.h[0].line(rate)
			l.Checked = set.h[1].share(l.Line)
			l.InPicture = share(picture[0].over(l.Line)+picture[1].over(l.Line), picture[0].pairs+picture[1].pairs)
			shares[kind][i] = m.found(same, l.Line, -1)
			l.Found = mean(shares[kind][i])
			for side := range l.BySide {
				l.BySide[side] = mean(m.found(same, l.Line, side))
			}
		}
	}
	m.shares = append(m.shares, shares)

	// The groups, at lines that let as many strangers through as today's.
	p := m.p
	lines := []*float32{&p.Join, &p.JoinOne, &p.JoinMean}
	for i, l := range lines {
		if len(m.models) == 0 {
			m.live[i] = accounts[0].share(*l)
			continue
		}
		*l = accounts[0].line(m.live[i])
	}
	r.Groups = m.groups(vec, p)
	m.models = append(m.models, r)
	return nil
}

// found is the share of each person's pairs at the line or above, those of
// one size class (-1: all). A person with no such pair is NaN.
func (m *faceMeasure) found(same []float32, line float32, side int) []float64 {
	n, over := make([]float64, len(m.people)), make([]float64, len(m.people))
	for i, c := range m.same {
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

// finish adds the ranges: the same people drawn again and again, with the
// models beside each other.
func (m *faceMeasure) finish(out *FaceComparison) {
	out.Faces, out.Copies, out.People, out.SamePerson, out.BySide = len(m.faces), m.left, len(m.people), len(m.same), m.bySide
	for h, idx := range m.halves {
		n := int64(len(idx))
		n = n*(n-1)/2 - int64(len(m.copies[h]))
		if h == 0 {
			out.Accounts.SetOn, out.Pictures.SetOn = n, int64(len(m.picture[h]))
		} else {
			out.Accounts.CheckedOn, out.Pictures.CheckedOn = n, int64(len(m.picture[h]))
		}
	}
	for i := range m.models {
		for kind, lines := range []*[3]FaceModelLine{&m.models[i].ByAccounts, &m.models[i].ByPictures} {
			for r := range lines {
				l := &lines[r]
				if !l.Enough || len(m.people) == 0 {
					continue
				}
				own, today := m.shares[i][kind][r], m.shares[0][kind][r]
				l.More = l.Found - mean(today)
				if len(m.people) < comparePeople {
					continue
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
		}
	}
	out.Models = m.models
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
		if f.person == 0 {
			continue
		}
		if spread[f.person] == nil {
			spread[f.person] = map[int64]bool{}
		}
		if holds[in[i]] == nil {
			holds[in[i]] = map[int]bool{}
		}
		spread[f.person][in[i]], holds[in[i]][f.person] = true, true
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
