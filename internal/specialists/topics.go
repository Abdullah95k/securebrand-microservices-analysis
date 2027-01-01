package specialists

import (
	"cmp"
	"context"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/embed"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
)

// What the model that makes the vectors, and the rerankers, are told to look
// for. In English, as their makers advise for every language.
const (
	findTexts  = "Given a topic, retrieve social media posts and comments from Iraq that are about it, said directly or only implied"
	findTopics = "Given a social media post or comment from Iraq, retrieve the topics it is about, said directly or only implied"
)

// candidates is how many of the nearest topics are looked at, at most.
const candidates = 40

// Near are the numbers of nearest topics a result is given for.
var Near = [4]int{5, 10, 20, candidates}

// A vectorWay compares texts and topics in one way.
type vectorWay struct {
	name string
	// with: the text goes with its post. stored: with the vectors ClickHouse
	// has already, and a comment's cut as there.
	with, stored bool
	// The side that is a search says what it looks for; the other is a text
	// as it is kept.
	textLooks, topicLooks string
}

var vectorWays = []vectorWay{
	{name: "text as stored, topic's name", stored: true},
	{name: "text as stored, topic as a search", stored: true, topicLooks: findTexts},
	{name: "text as a search, topic's name", textLooks: findTopics},
	{name: "text with its post, topic's name", with: true},
	{name: "text with its post, topic as a search", with: true, topicLooks: findTexts},
	{name: "text with its post as a search, topic's name", with: true, textLooks: findTopics},
}

// Report is what was measured. It holds counts only.
type Report struct {
	Topics, Names int // on our lists
	// Today is how far today's second reading, and the run's other models,
	// agree with today's first.
	Today  []Read
	Found  []Found
	Picked []Read
	Scores []Scores
	ByCode []Names
	// Listed and Areas belong to the ready-made classifiers (ready.go).
	Listed []Listed
	Areas  []Read
	// Failed are the rerankers and classifiers that gave up, and why.
	Failed []string
}

// Found says whether the topics that both of today's readings gave are among
// those nearest to the text.
type Found struct {
	Kind, Way string
	// Texts have such topics, Topics is how many.
	Texts, Topics int
	// In is the share of the topics, All that of the texts with every one of
	// theirs, among the nearest Near.
	In, All [len(Near)]float64
	// Either texts have a topic from either reading; Every is the share of them
	// with every such topic among the nearest: a request that lists only these
	// would lose nothing that either reading found.
	Either int
	Every  [len(Near)]float64
	// Single topics were given by one of the two readings only.
	Single   int
	SingleIn float64 // the share among the nearest 40
	// Best: the rerankers were given this way's nearest topics.
	Best bool
}

// Read is how far one way's topics agree with today's first reading.
type Read struct {
	Kind, Way string
	// From: the way chose among so many of the nearest topics (0: all).
	From                 int
	Texts                int
	InCommon, Same, Area pipeline.Agreement
	// Given counts the topics: today's, those the way gave too, and its own.
	Given pipeline.Finding
}

// Scores are how a reranker's scores lie, for the topics both readings gave
// and for those neither did: the lower tenth, the middle, the upper tenth.
type Scores struct {
	Kind, Model  string
	Both, None   [3]float64
	Took         time.Duration // a text, the middle
	Texts, Pairs int
}

// given are the topics that both readings gave, and that only one did.
func given(x Text) (both, single map[string]bool) {
	both, single = map[string]bool{}, map[string]bool{}
	for _, id := range x.First.Topics {
		if slices.Contains(x.Second.Topics, id) {
			both[id] = true
		} else {
			single[id] = true
		}
	}
	for _, id := range x.Second.Topics {
		if !both[id] {
			single[id] = true
		}
	}
	delete(both, other)
	delete(single, other)
	return both, single
}

// Unit cuts a vector to dims values and makes it one long.
func Unit(v []float32, dims int) []float32 {
	v = v[:min(dims, len(v))]
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	out := make([]float32, len(v))
	if sum == 0 {
		return out
	}
	by := float32(1 / math.Sqrt(sum))
	for i, x := range v {
		out[i] = x * by
	}
	return out
}

// nearestTo lists the n topics nearest to a text, the nearest first.
func nearestTo(text []float32, topics [][]float32, n int) []int {
	like, order := make([]float32, len(topics)), make([]int, len(topics))
	for i, v := range topics {
		order[i] = i
		for j := range min(len(text), len(v)) {
			like[i] += text[j] * v[j]
		}
	}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(like[b], like[a]) })
	return order[:min(n, len(order))]
}

// nearest compares texts and topics in these ways, and returns for each text
// its nearest topics in the way that found most, for its kind.
func (t *Trial) nearest(ctx context.Context, ways []vectorWay, texts []Text, r *Report) ([][]string, error) {
	list := topicList(t.P.Taxonomy())
	names := make([]string, len(list))
	for i, c := range list {
		names[i] = c.name
	}
	// Each set of texts is asked for once.
	type side struct {
		topics, with bool
		looks        string
	}
	sets := map[side][][]float32{}
	get := func(s side) ([][]float32, error) {
		if v, ok := sets[s]; ok {
			return v, nil
		}
		var in []string
		switch {
		case s.topics:
			in = names
		default:
			for _, x := range texts {
				switch {
				case !s.with:
					in = append(in, x.Alone)
				case x.Kind == Comments:
					in = append(in, x.With)
				}
			}
		}
		v, err := t.vectors(ctx, len(sets)+1, s.looks, in)
		if err != nil {
			return nil, err
		}
		sets[s] = v
		return v, nil
	}
	kinds := groups(texts)
	near := make([][]string, len(texts))
	for _, g := range kinds {
		if g.kind == Nameless { // of the comments
			continue
		}
		parts := slices.DeleteFunc(slices.Clone(kinds), func(p group) bool { return p.kind != g.kind && (p.kind != Nameless || g.kind != Comments) })
		best, most := "", -1.0
		for _, w := range ways {
			if w.with && g.kind == Posts {
				continue
			}
			tv, err := get(side{topics: true, looks: w.topicLooks})
			if err != nil {
				return nil, err
			}
			xv, err := get(side{with: w.with, looks: w.textLooks})
			if err != nil {
				return nil, err
			}
			dims := math.MaxInt
			if w.stored && g.kind == Comments {
				dims = t.StoredDims
			}
			units := make([][]float32, len(tv))
			for i, v := range tv {
				units[i] = Unit(v, dims)
			}
			at := make([][]string, len(texts))
			n := 0 // the text's place in its set
			for i, x := range texts {
				if x.Kind == g.kind {
					for _, j := range nearestTo(Unit(xv[n], dims), units, candidates) {
						at[i] = append(at[i], list[j].id)
					}
				}
				if !w.with || x.Kind == Comments {
					n++
				}
			}
			for _, p := range parts {
				f := found(p.kind, w.name, p.of(texts), pickAt(at, p.at))
				r.Found = append(r.Found, f)
				if p.kind == g.kind && f.In[len(Near)-1] > most {
					best, most = w.name, f.In[len(Near)-1]
					for _, i := range g.at {
						near[i] = at[i]
					}
				}
			}
		}
		for i := range r.Found {
			f := &r.Found[i]
			f.Best = f.Best || f.Way == best && slices.ContainsFunc(parts, func(p group) bool { return p.kind == f.Kind })
		}
		for _, p := range parts {
			of, nearest := p.of(texts), pickAt(near, p.at)
			for n := 1; n <= 3; n++ {
				r.Picked = append(r.Picked, read(p.kind, "vectors alone, "+nearestRule(n).name, of, func(i int) []string { return top(nearest[i], n) }))
			}
		}
	}
	return near, nil
}

// pickAt are the lists at these places.
func pickAt(lists [][]string, at []int) [][]string {
	out := make([][]string, len(at))
	for i, n := range at {
		out[i] = lists[n]
	}
	return out
}

// top are the first n of a list, or all of it.
func top(ids []string, n int) []string { return ids[:min(n, len(ids))] }

// found counts where the topics that both readings gave stand.
func found(kind, way string, of []Text, near [][]string) Found {
	f := Found{Kind: kind, Way: way}
	for i, x := range of {
		both, single := given(x)
		nearest := near[i]
		if len(both) > 0 {
			f.Texts++
			f.Topics += len(both)
			for k, n := range Near {
				in := 0
				for _, id := range top(nearest, n) {
					if both[id] {
						in++
					}
				}
				f.In[k] += float64(in)
				if in == len(both) {
					f.All[k]++
				}
			}
		}
		if all := len(both) + len(single); all > 0 {
			f.Either++
			for k, n := range Near {
				in := 0
				for _, id := range top(nearest, n) {
					if both[id] || single[id] {
						in++
					}
				}
				if in == all {
					f.Every[k]++
				}
			}
		}
		f.Single += len(single)
		for _, id := range nearest {
			if single[id] {
				f.SingleIn++
			}
		}
	}
	for k := range Near {
		f.In[k] /= float64(max(f.Topics, 1))
		f.All[k] /= float64(max(f.Texts, 1))
		f.Every[k] /= float64(max(f.Either, 1))
	}
	f.SingleIn /= float64(max(f.Single, 1))
	return f
}

// read holds a way's topics against today's first reading. No topic, in either:
// the text has none of the list, which the list calls "other".
func read(kind, way string, of []Text, topics func(int) []string) Read {
	some := func(ids []string) *core.Result {
		if len(ids) == 0 {
			ids = []string{other}
		}
		return &core.Result{Topics: ids}
	}
	var pairs []pipeline.TrialPair
	for i, x := range of {
		pairs = append(pairs, pipeline.TrialPair{Request: x.Request, Today: some(x.First.Topics), Other: some(topics(i))})
	}
	r := Read{Kind: kind, Way: way, Texts: len(pairs), Given: pipeline.Given(pairs)[0]}
	for _, a := range pipeline.Agreements(pairs) {
		switch a.Field {
		case pipeline.FieldTopicInCommon:
			r.InCommon = a
		case pipeline.FieldTopicsSame:
			r.Same = a
		case pipeline.FieldAreaInCommon:
			r.Area = a
		}
	}
	return r
}

// asToday is how far today's second reading, and the run's other models, agree
// with today's first.
func asToday(kind string, of []Text) []Read {
	out := []Read{read(kind, "today's model again", of, func(i int) []string { return of[i].Second.Topics })}
	ways := map[string][]Text{}
	for _, x := range of {
		for w := range x.Others {
			ways[w] = append(ways[w], x)
		}
	}
	names := make([]string, 0, len(ways))
	for w := range ways {
		names = append(names, w)
	}
	slices.Sort(names)
	for _, w := range names {
		out = append(out, read(kind, w, ways[w], func(i int) []string { return ways[w][i].Others[w].Topics }))
	}
	// What a comment would get if nobody looked at it.
	if under := slices.DeleteFunc(slices.Clone(of), func(x Text) bool { return x.Post == nil }); len(under) > 0 {
		out = append(out, read(kind, "the topics of its post", under, func(i int) []string { return under[i].Post }))
	}
	return out
}

// A rule turns scores into topics. The lines are fixed before anything is
// measured: fitted to today's model, they would learn from its answers.
type rule struct {
	name string
	most int
	over float64
}

func nearestRule(n int) rule {
	return rule{name: []string{"", "the best one", "the best two", "the best three"}[n], most: n}
}

var rules = []rule{nearestRule(1), nearestRule(2), {name: "over 0.5, at most three", most: 3, over: 0.5}, {name: "over 0.9, at most three", most: 3, over: 0.9}}

// rerank has a model score each text's nearest topics, and holds what the
// rules make of it against today's reading.
func (t *Trial) rerank(ctx context.Context, set int, rr *embed.Reranker, texts []Text, near [][]string, r *Report) error {
	list := topicList(t.P.Taxonomy())
	names := map[string]string{}
	for _, c := range list {
		names[c.id] = c.name
	}
	scores, took := make([][]float64, len(texts)), make([]time.Duration, len(texts))
	var mu sync.Mutex
	failed := 0
	err := each(len(texts), func(i int) error {
		docs := make([]string, len(near[i]))
		for j, id := range near[i] {
			docs[j] = names[id]
		}
		err := t.again(ctx, func() error {
			start := time.Now()
			got, err := rr.Score(ctx, texts[i].With, docs)
			if err != nil {
				return err
			}
			scores[i], took[i] = got.Scores, time.Since(start)
			return t.book(ctx, rr.Model, set+1, i+1, 1, got.Tokens, got.USD, took[i])
		})
		if err == nil || ctx.Err() != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		// A text without an answer is left out; a model without any is given up.
		if failed++; failed > giveUp || refused(err) {
			return err
		}
		return nil
	})
	for _, g := range groups(texts) {
		var of []Text
		var at []int
		s := Scores{Kind: g.kind, Model: rr.Model}
		var yes, no []float64
		var times []time.Duration
		for _, i := range g.at {
			x := texts[i]
			if scores[i] == nil {
				continue
			}
			of, at, times = append(of, x), append(at, i), append(times, took[i])
			both, single := given(x)
			for j, id := range near[i] {
				switch {
				case both[id]:
					yes = append(yes, scores[i][j])
				case !single[id]:
					no = append(no, scores[i][j])
				}
				s.Pairs++
			}
		}
		if len(of) == 0 {
			continue
		}
		slices.Sort(times)
		s.Texts, s.Took, s.Both, s.None = len(of), times[len(times)/2], spread(yes), spread(no)
		r.Scores = append(r.Scores, s)
		for _, rl := range rules {
			for _, from := range Near {
				x := read(g.kind, rr.Model+", "+rl.name, of, func(i int) []string {
					return rl.pick(top(near[at[i]], from), scores[at[i]])
				})
				x.From = from
				r.Picked = append(r.Picked, x)
			}
		}
	}
	return err
}

// giveUp is how many texts may stay without an answer.
const giveUp = 20

// pick are the topics that a rule takes, the best first.
func (r rule) pick(ids []string, scores []float64) []string {
	order := make([]int, len(ids))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(scores[b], scores[a]) })
	var out []string
	for _, i := range order[:min(r.most, len(order))] {
		if scores[i] >= r.over {
			out = append(out, ids[i])
		}
	}
	return out
}

func spread(xs []float64) (out [3]float64) {
	if len(xs) == 0 {
		return out
	}
	slices.Sort(xs)
	for i, q := range []float64{0.1, 0.5, 0.9} {
		out[i] = xs[int(q*float64(len(xs)-1))]
	}
	return out
}
