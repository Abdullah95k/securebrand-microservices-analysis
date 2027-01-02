// Package specialists measures what methods made for one task alone find in
// the texts of a trial of models (the owner, 1 January 2027: look at each task
// the AI does, and find the best model for it): topics by comparing vectors,
// topics by a reranker, names by our own list. Each is held against today's
// model, which read every one of these texts twice. Nothing live reads any of
// it, and only what it cost is kept.
package specialists

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/embed"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// Letters of a text that are compared: a vector stands for so many at most
// (internal/vectors), and a comment's post helps with its beginning.
const (
	TextMost = 1500
	postMost = 600
)

// Kinds of text, measured apart: a comment is short, and often about what its
// post says. Of the comments, those in which neither of today's readings found
// a name are also measured by themselves: small models could take them over
// first, for names are the harder task.
const (
	Posts    = "posts"
	Comments = "comments"
	Nameless = "comments without a name"
)

// group is a kind of text, and the places of its texts.
type group struct {
	kind string
	at   []int
}

// groups are the kinds that the texts have: Posts, Comments, Nameless.
func groups(texts []Text) []group {
	all := []group{{kind: Posts}, {kind: Comments}, {kind: Nameless}}
	for i, x := range texts {
		for k := range all {
			if x.Is(all[k].kind) {
				all[k].at = append(all[k].at, i)
			}
		}
	}
	return slices.DeleteFunc(all, func(g group) bool { return len(g.at) == 0 })
}

// of are the group's texts.
func (g group) of(texts []Text) []Text {
	out := make([]Text, len(g.at))
	for i, n := range g.at {
		out[i] = texts[n]
	}
	return out
}

// Text is one text of the run, with today's two readings of it.
type Text struct {
	Kind    string
	Request int // texts read together aren't independent
	// Alone is the text as it leaves the service; With has its post, and the
	// comment it answers, beside it (a post: the same as Alone).
	Alone, With string
	First       *core.Result
	Second      *core.Result
	// Others are the run's other models' readings, by their way.
	Others map[string]*core.Result
	// Post are the topics that the post of a comment was live read with; nil:
	// it wasn't read.
	Post []string

	trial  store.TrialText     // its place in the run
	ask    prompt.TopicsItem   // as its topics alone are asked for (teachers.go)
	own    []entities.Match    // names found by code in the text itself
	around map[string]bool     // and only in what stands around it
	spelt  map[string][]string // the clear ones, as the text writes them
	page   map[string]bool     // those in the page's own name
	begin  map[string]bool     // those in the text's first 1,500 letters
	untagd map[string]bool     // those it also has outside its hashtags
	inside map[string]bool     // those it has only inside a longer name of the list
	follow map[string]bool     // those that a client follows
}

// Is says whether the text is of this kind.
func (x *Text) Is(kind string) bool {
	if kind == Nameless {
		return x.Kind == Comments && len(x.First.Entities) == 0 && len(x.Second.Entities) == 0
	}
	return x.Kind == kind
}

// Trial measures a run's texts.
type Trial struct {
	P   *pipeline.Pipeline
	Run string
	// Vectors are the numbers for texts, as the live job asks for them. With
	// instruct, the texts are searches and that is what they look for. nil:
	// only what costs nothing is measured.
	Vectors func(ctx context.Context, instruct string, texts []string) (vecs [][]float32, tokens int, err error)
	Model   string // of Vectors
	// StoredDims is how much of a comment's vector ClickHouse keeps.
	StoredDims int
	// Rerankers by model. None: vectors alone.
	Rerankers []*embed.Reranker
	// MaxUSD ends the paid part once it has cost this much. A reranker then
	// has read only the first texts: of requests numbered at random.
	MaxUSD float64
	// Pause is the first wait before a request is tried again.
	Pause time.Duration

	mu    sync.Mutex
	spent float64
}

// ErrSpent: what this run may cost is used up.
var ErrSpent = errors.New("the money for this run is used up")

// costRun is the name the costs are kept under, beside the trial's own run:
// they count in what all trials cost, and not as a reading of its texts.
func (t *Trial) costRun() string { return "specialists:" + t.Run }

// Texts loads the run's texts that today's model read twice and that are still
// there.
func (t *Trial) Texts(ctx context.Context) ([]Text, error) {
	st := t.P.Store
	places, err := st.TrialTexts(ctx, t.Run)
	if err != nil {
		return nil, err
	}
	items, err := st.TrialItems(ctx, places)
	if err != nil {
		return nil, err
	}
	readings, err := st.TrialReadings(ctx, t.Run)
	if err != nil {
		return nil, err
	}
	type key struct {
		id   string
		pass int
	}
	today, others := map[key]*core.Result{}, map[string]map[string]*core.Result{}
	for i := range readings {
		r := &readings[i]
		if r.Way == pipeline.TrialToday {
			today[key{r.ContentID, r.Pass}] = &r.Result
			continue
		}
		if others[r.ContentID] == nil {
			others[r.ContentID] = map[string]*core.Result{}
		}
		others[r.ContentID][r.Way] = &r.Result
	}
	var near []string
	for _, it := range items {
		for _, id := range []string{it.ThreadID, it.ParentID} {
			if id != "" && id != it.ContentID {
				near = append(near, id)
			}
		}
	}
	slices.Sort(near)
	near = slices.Compact(near)
	context, err := st.ItemsByID(ctx, near)
	if err != nil {
		return nil, err
	}
	live, err := st.TopicsNow(ctx, near)
	if err != nil {
		return nil, err
	}
	followed, err := st.LoadNames(ctx)
	if err != nil {
		return nil, err
	}
	reg, tax := t.P.Entities(), t.P.Taxonomy()
	var out []Text
	for _, p := range places {
		it, ok := items[p.ContentID]
		first, second := today[key{p.ContentID, 1}], today[key{p.ContentID, 2}]
		if !ok || first == nil || second == nil {
			continue
		}
		x := Text{Kind: Posts, Request: p.Request, First: first, Second: second, Others: others[p.ContentID], trial: p,
			Alone: t.P.Outbound(it.Text, it.RemoveSpans, TextMost), own: reg.Find(it.Text), around: map[string]bool{},
			spelt: reg.Spellings(it.Text), begin: namedIn(reg, textnorm.Truncate(it.Text, TextMost)), untagd: namedIn(reg, hashtag.ReplaceAllString(it.Text, " ")),
			inside: reg.Inside(it.Text), follow: map[string]bool{}}
		for id, as := range x.spelt {
			x.follow[id] = pipeline.Followed(reg, followed, id, as)
		}
		x.With = x.Alone
		x.ask = prompt.TopicsItem{Kind: it.Kind, Text: x.Alone}
		page := it.SourceName
		if it.Kind != core.KindPost {
			x.Kind = Comments
			if ids, ok := live[it.ThreadID]; ok && it.ThreadID != it.ContentID {
				// Also names stand among them ("@"), and topics no longer listed.
				x.Post = slices.DeleteFunc(append([]string{}, ids...), func(id string) bool { return !tax.Valid(id) })
			}
			if par, ok := context[it.ParentID]; ok && it.ParentID != it.ThreadID {
				x.ask.ParentText = t.P.Outbound(par.Text, par.RemoveSpans, 300)
				x.With += "\n\nIt answers: " + x.ask.ParentText
				x.near(reg, par.Text)
			}
			if post, ok := context[it.ThreadID]; ok {
				x.ask.Post = t.P.Outbound(post.Text, post.RemoveSpans, postMost)
				x.With += "\n\nUnder the post: " + x.ask.Post
				x.near(reg, post.Text)
				page = post.SourceName
			}
		}
		x.ask.Page = page
		x.near(reg, page)
		x.page = namedIn(reg, page)
		for _, m := range x.own {
			delete(x.around, m.EntityID)
		}
		out = append(out, x)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("run %q has no text that today's model read twice", t.Run)
	}
	return out, nil
}

func (x *Text) near(reg *entities.Registry, text string) { maps.Copy(x.around, namedIn(reg, text)) }

var hashtag = regexp.MustCompile(`#\S+`)

func namedIn(reg *entities.Registry, text string) map[string]bool {
	out := map[string]bool{}
	for _, m := range reg.Find(text) {
		out[m.EntityID] = true
	}
	return out
}

// topic is one of the list, in words.
type topic struct{ id, name, en, ar string }

// topicList are the topics in words, each with the one it belongs to. "other"
// means that nothing fits: no text is near it.
func topicList(tax *taxonomy.Taxonomy) []topic {
	var out []topic
	for _, id := range tax.IDs() {
		c, _ := tax.Get(id)
		if id == other {
			continue
		}
		name := c.EN + " / " + c.AR
		if i := strings.LastIndex(id, "."); i > 0 {
			p, _ := tax.Get(id[:i])
			name += " (" + p.EN + " / " + p.AR + ")"
		}
		out = append(out, topic{id, name, c.EN, c.AR})
	}
	return out
}

const other = "other"

// book keeps what a request cost, and ends the run at its limit.
func (t *Trial) book(ctx context.Context, model string, set, request, texts, tokens int, usd float64, took time.Duration) error {
	if usd == 0 {
		usd = t.P.Pricing.Cost(model, provider.Usage{InputTokens: tokens}, false)
	}
	t.mu.Lock()
	t.spent += usd
	t.mu.Unlock()
	return t.P.Store.SaveTrialRequest(ctx, t.costRun(), store.TrialRequest{Way: model, Pass: set, Request: request, Model: model, Outcome: store.TrialOK,
		Texts: texts, Answered: texts, Input: tokens, LatencyMS: took.Milliseconds(), CostUSD: usd}, nil, false)
}

// Spent is what the run has cost so far.
func (t *Trial) Spent() float64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.spent
}

// again tries a request four times, unless the server says that the request
// itself is wrong, or the money is used up.
func (t *Trial) again(ctx context.Context, ask func() error) (err error) {
	wait := t.Pause
	for try := range 4 {
		if t.Spent() >= t.MaxUSD {
			return ErrSpent
		}
		if try > 0 {
			select {
			case <-ctx.Done():
				return errors.Join(ctx.Err(), err)
			case <-time.After(wait):
			}
			wait *= 3
		}
		if err = ask(); err == nil {
			return nil
		}
		var s *embed.StatusError
		if errors.As(err, &s) && s.Status < 500 && s.Status != 429 && s.Status != 408 {
			return err
		}
	}
	return err
}

// atOnce is how many requests wait for an answer side by side.
const atOnce = 8

// each calls fn for 0 to n-1, several at once. After an error nothing new is
// begun; what is under way is finished, for it is paid already.
func each(n int, fn func(int) error) error {
	next := make(chan int, n)
	for i := range n {
		next <- i
	}
	close(next)
	var wg sync.WaitGroup
	var once sync.Once
	var first error
	var failed atomic.Bool
	for range min(atOnce, n) {
		wg.Go(func() {
			for i := range next {
				if failed.Load() {
					return
				}
				if err := fn(i); err != nil {
					once.Do(func() { first = err })
					failed.Store(true)
					return
				}
			}
		})
	}
	wg.Wait()
	return first
}

// perRequest is how many texts one request for vectors holds.
const perRequest = 64

// vectors asks for the vectors of texts.
func (t *Trial) vectors(ctx context.Context, set int, instruct string, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	err := each((len(texts)+perRequest-1)/perRequest, func(n int) error {
		part := texts[n*perRequest : min((n+1)*perRequest, len(texts))]
		return t.again(ctx, func() error {
			start := time.Now()
			vecs, tokens, err := t.Vectors(ctx, instruct, part)
			if err != nil {
				return err
			}
			copy(out[n*perRequest:], vecs)
			return t.book(ctx, t.Model, set, n+1, len(part), tokens, 0, time.Since(start))
		})
	})
	return out, err
}

// pairBytes is what a reranker reads around each pair, in bytes: its own
// words, and our instruction.
const pairBytes = 300

// Expected is about what measuring these texts costs, and what all trials
// have cost so far.
func (t *Trial) Expected(ctx context.Context, texts []Text) (usd, spent float64, err error) {
	topics := topicList(t.P.Taxonomy())
	names, alone, with := 0, 0, 0
	for _, c := range topics {
		names += len(c.name)
	}
	for _, x := range texts {
		alone += len(x.Alone)
		with += len(x.With)
	}
	read := func(model string, bytes int) float64 {
		return t.P.Pricing.Estimate(model, 0, bytes, 0, 0, false).MissUSD
	}
	usd = read(t.Model, 2*(names+alone+with)) // each as kept and as a search
	for _, r := range t.Rerankers {
		usd += read(r.Model, candidates*(with+len(texts)*(pairBytes+names/max(len(topics), 1))))
	}
	spent, err = t.P.Store.TrialSpend(ctx)
	return usd, spent, err
}

// Measure has the texts measured, and returns what was found as far as it got:
// a reranker that doesn't answer, or money that is used up, ends its own part.
func (t *Trial) Measure(ctx context.Context, texts []Text) (*Report, error) {
	tax := t.P.Taxonomy()
	r := &Report{Topics: len(topicList(tax)), Names: t.P.Entities().Len()}
	for _, g := range groups(texts) {
		of := g.of(texts)
		r.Today = append(r.Today, asToday(g.kind, of)...)
		if g.kind != Nameless {
			r.ByCode = append(r.ByCode, t.names(g.kind, of))
		}
	}
	if t.Vectors == nil { // the names alone
		return r, nil
	}
	near, err := t.nearest(ctx, vectorWays, texts, r)
	if err != nil {
		return r, err
	}
	for i, rr := range t.Rerankers {
		if err := t.rerank(ctx, i, rr, texts, near, r); err != nil {
			if ctx.Err() != nil {
				return r, err
			}
			slog.Warn("analysis: a reranker on trial gave up", "model", rr.Model, "error", err)
			r.Failed = append(r.Failed, rr.Model+": "+err.Error())
		}
	}
	return r, nil
}

// Stored asks for the vectors of texts as the live job does; set numbers the
// call, so that its costs are kept apart from the run's others.
func (t *Trial) Stored(ctx context.Context, set int, texts []string) ([][]float32, error) {
	return t.vectors(ctx, set, "", texts)
}
