package specialists

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// Which open model could teach a small one of our own the topics: each names
// the topics, and nothing else, of a run's texts, and is held against both of
// today's readings. Two that agree make a surer label than one, so every pair
// is counted, too. Today's model itself teaches nothing (its terms).

const (
	// asked is how many texts a request for topics holds.
	asked = 20
	// topicsOut is the answer expected for a text, in tokens, on the high
	// side; an answer may take thinkMost more, for a model that thinks
	// though it is told not to, and mostOut a text.
	topicsOut, mostOut, thinkMost = 50, 150, 2000
)

// Teachers asks the models.
type Teachers struct {
	P *pipeline.Pipeline
	// Others answers for the models.
	Others provider.Provider
	// Run is the trial whose texts are read.
	Run string
	// MaxUSD is what all its models together may cost, AllUSD what every
	// trial may.
	MaxUSD, AllUSD float64
}

// teachRun is the name the answers are kept under: the run's own readings are
// whole ones, and stay apart.
func teachRun(run string) string { return "teachers:" + run }

// Ask has every model read the texts, the cheapest first, and goes on where an
// earlier call stopped. Without enough money the dearest stays behind, and has
// read only the first requests: numbered at random, half-way through any kind.
// It returns whether the money was enough; before is told the cost at most.
func (t *Teachers) Ask(ctx context.Context, ways []pipeline.ModelWay, texts []Text, before func(usd, spent float64) error) (enough bool, err error) {
	st, run := t.P.Store, teachRun(t.Run)
	places, err := st.TrialTexts(ctx, run)
	if err != nil {
		return false, err
	}
	if len(places) == 0 {
		places = pack(texts)
		if err := st.SaveTrialTexts(ctx, run, places); err != nil {
			return false, err
		}
	}
	questions := t.questions(places, texts)
	trial := &pipeline.ModelTrial{P: t.P, Others: t.Others, Run: run}
	costs, sum := map[string]float64{}, 0.0
	for _, w := range ways {
		usd, _, err := trial.Expected(ctx, []pipeline.ModelWay{w}, questions)
		if err != nil {
			return false, err
		}
		costs[w.Name()] = usd
		sum += usd
	}
	all, err := st.TrialSpend(ctx)
	if err != nil {
		return false, err
	}
	requests, err := st.TrialRequests(ctx, run)
	if err != nil {
		return false, err
	}
	left := t.MaxUSD
	for _, r := range requests {
		left -= r.CostUSD
	}
	// What it may cost, not what is expected, must fit: the run ends there.
	if most := min(sum, left); all+most > t.AllUSD {
		return false, fmt.Errorf("about $%.2f, and all trials so far cost $%.2f: above --all-usd %.2f", most, all, t.AllUSD)
	}
	if err := before(sum, all); err != nil {
		return false, err
	}
	trial.MaxUSD = all + left
	ways = slices.Clone(ways)
	slices.SortStableFunc(ways, func(a, b pipeline.ModelWay) int { return cmp.Compare(costs[a.Name()], costs[b.Name()]) })
	for _, w := range ways {
		err := trial.Ask(ctx, []pipeline.ModelWay{w}, questions)
		if errors.Is(err, pipeline.ErrTrialSpent) && ctx.Err() == nil {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	return true, nil
}

// pack puts the texts into requests: posts and comments apart, in the order of
// their places (drawn at random), and the requests mixed.
func pack(texts []Text) []store.TrialText {
	var requests [][]store.TrialText
	for _, kind := range []string{Posts, Comments} {
		var of []store.TrialText
		for _, x := range texts {
			if x.Kind == kind {
				of = append(of, x.trial)
			}
		}
		slices.SortFunc(of, func(a, b store.TrialText) int { return cmp.Compare(a.Place, b.Place) })
		requests = slices.AppendSeq(requests, slices.Chunk(of, asked))
	}
	rnd := rand.New(rand.NewPCG(1, 1)) // #nosec G404 -- a sample's order
	rnd.Shuffle(len(requests), func(i, j int) { requests[i], requests[j] = requests[j], requests[i] })
	var out []store.TrialText
	for i, r := range requests {
		for _, x := range r {
			x.Request = i + 1
			out = append(out, x)
		}
	}
	return out
}

// questions are the requests; a text that is gone since is left out.
func (t *Teachers) questions(places []store.TrialText, texts []Text) []pipeline.TrialQuestion {
	tax, by := t.P.Taxonomy(), map[string]Text{}
	for _, x := range texts {
		by[x.trial.ContentID] = x
	}
	system, schema := prompt.TopicsSystem(tax), prompt.TopicsSchema(tax, true)
	var out []pipeline.TrialQuestion
	for i := 0; i < len(places); {
		n := places[i].Request
		var ids []string
		var items []prompt.TopicsItem
		for ; i < len(places) && places[i].Request == n; i++ {
			if x, ok := by[places[i].ContentID]; ok {
				x.ask.I = len(items) + 1
				ids, items = append(ids, x.trial.ContentID), append(items, x.ask)
			}
		}
		if len(items) == 0 {
			continue
		}
		user := prompt.TopicsUser(items)
		out = append(out, pipeline.TrialQuestion{Request: n, Size: len(items), Out: topicsOut * len(items),
			Build: func(_ context.Context, model string) (provider.Request, error) {
				return provider.Request{Model: model, System: system, User: user, Schema: schema, SchemaName: "topics", MaxTokens: thinkMost + mostOut*len(items)}, nil
			},
			Loose: prompt.TopicsSchema(tax, false),
			Check: func(answer string) (map[string]any, int) {
				got, wrong, err := prompt.ParseTopics(answer, len(items), tax)
				if err != nil {
					return nil, 0
				}
				out := map[string]any{}
				for i, topics := range got {
					out[ids[i-1]] = core.Result{Topics: topics}
				}
				return out, wrong
			}})
	}
	return out
}

// Lesson is how one model's topics stand beside today's two readings.
type Lesson struct {
	Kind, Way string
	// First and Second are its agreement with each of today's readings.
	First, Second Read
	// Texts it was to read, the run's; Answered those it did.
	Texts, Answered int
	// Topics it gave, without "other"; None is how many texts got none.
	Topics, None int
	Labels
}

// Labels say how good the topics would be as labels, as far as today's two
// readings can tell: Right of Topics are in either of them, Sure in both.
type Labels struct {
	Right, Sure int
	// Of the topics that both of today's readings gave (Known), Found are
	// there.
	Known, Found int
}

// Pair is what two models say together: a label only where both agree.
type Pair struct {
	Kind, A, B string
	Texts      int // both answered
	Same       int // and gave the same topics
	// Some texts have a topic that both gave, Topics is how many; None are
	// those where both gave none, NoneRight those of them where one of
	// today's readings gave none either.
	Some, Topics    int
	None, NoneRight int
	Labels
}

// Asked is what came of a model's requests.
type Asked struct {
	Way                             string
	Requests                        int
	Outcomes                        map[string]int
	Texts, Answered, Wrong          int // Wrong topics aren't on the list
	Input, Cached, Output, Thinking int // tokens
	Took                            time.Duration
	USD                             float64
	Reason                          string // why the last one failed, if one did
}

// Lessons is what was measured: counts only.
type Lessons struct {
	Today   []Read // today's second reading beside the first
	Asked   []Asked
	Lessons []Lesson
	Pairs   []Pair
}

// Report holds what the models said against today's readings.
func (t *Teachers) Report(ctx context.Context, texts []Text) (*Lessons, error) {
	st, run := t.P.Store, teachRun(t.Run)
	requests, err := st.TrialRequests(ctx, run)
	if err != nil {
		return nil, err
	}
	readings, err := st.TrialReadings(ctx, run)
	if err != nil {
		return nil, err
	}
	r := &Lessons{Asked: askedOf(requests)}
	said := map[string]map[string][]string{}
	for _, a := range r.Asked {
		said[a.Way] = map[string][]string{}
	}
	for _, x := range readings {
		if by := said[x.Way]; by != nil {
			by[x.ContentID] = x.Result.Topics
		}
	}
	for _, kind := range []string{Posts, Comments} {
		var of []Text
		for _, x := range texts {
			if x.Kind == kind {
				of = append(of, x)
			}
		}
		if len(of) == 0 {
			continue
		}
		r.Today = append(r.Today, read(kind, "today's model again", of, func(i int) []string { return of[i].Second.Topics }))
		for i, a := range r.Asked {
			r.Lessons = append(r.Lessons, lesson(kind, a.Way, of, said[a.Way]))
			for _, b := range r.Asked[i+1:] {
				if p := pairOf(kind, a.Way, b.Way, of, said[a.Way], said[b.Way]); p.Texts > 0 {
					r.Pairs = append(r.Pairs, p)
				}
			}
		}
	}
	return r, nil
}

func askedOf(requests []store.TrialRequest) []Asked {
	var out []Asked
	took := map[string][]int64{}
	for _, q := range requests {
		i := slices.IndexFunc(out, func(a Asked) bool { return a.Way == q.Way })
		if i < 0 {
			i = len(out)
			out = append(out, Asked{Way: q.Way, Outcomes: map[string]int{}})
		}
		a := &out[i]
		a.Requests++
		a.Outcomes[q.Outcome]++
		if q.Error != "" {
			a.Reason = q.Error
		}
		a.Texts += q.Texts
		a.Answered += q.Answered
		a.Wrong += q.InvalidTopics
		a.Input += q.Input
		a.Cached += q.Cached
		a.Output += q.Output
		a.Thinking += q.Thinking
		a.USD += q.CostUSD
		took[q.Way] = append(took[q.Way], q.LatencyMS)
	}
	for i := range out {
		ms := took[out[i].Way]
		slices.Sort(ms)
		out[i].Took = time.Duration(ms[len(ms)/2]) * time.Millisecond
	}
	return out
}

// named are topics without "other", which says that none fits.
func named(ids []string) (out []string) {
	for _, id := range ids {
		if id != other && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// add counts a text's labels.
func (l *Labels) add(x Text, ids []string) {
	both, single := given(x)
	l.Known += len(both)
	for _, id := range ids {
		switch {
		case both[id]:
			l.Right++
			l.Sure++
			l.Found++
		case single[id]:
			l.Right++
		}
	}
}

func lesson(kind, way string, texts []Text, said map[string][]string) Lesson {
	l := Lesson{Kind: kind, Way: way, Texts: len(texts)}
	var of, turned []Text
	var topics [][]string
	for _, x := range texts {
		ids, ok := said[x.trial.ContentID]
		if !ok {
			continue
		}
		of, topics = append(of, x), append(topics, ids)
		x.First, x.Second = x.Second, x.First
		turned = append(turned, x)
		ids = named(ids)
		if len(ids) == 0 {
			l.None++
		}
		l.Topics += len(ids)
		l.add(x, ids)
	}
	l.Answered = len(of)
	at := func(i int) []string { return topics[i] }
	l.First, l.Second = read(kind, way, of, at), read(kind, way, turned, at)
	return l
}

func pairOf(kind, a, b string, texts []Text, saidA, saidB map[string][]string) Pair {
	p := Pair{Kind: kind, A: a, B: b}
	for _, x := range texts {
		ia, okA := saidA[x.trial.ContentID]
		ib, okB := saidB[x.trial.ContentID]
		if !okA || !okB {
			continue
		}
		p.Texts++
		ia, ib = named(ia), named(ib)
		var both []string
		for _, id := range ia {
			if slices.Contains(ib, id) {
				both = append(both, id)
			}
		}
		if len(both) == len(ia) && len(both) == len(ib) {
			p.Same++
		}
		switch {
		case len(both) > 0:
			p.Some++
		case len(ia)+len(ib) == 0:
			p.None++
			if len(named(x.First.Topics)) == 0 || len(named(x.Second.Topics)) == 0 {
				p.NoneRight++
			}
		}
		p.Topics += len(both)
		p.add(x, both)
	}
	return p
}
