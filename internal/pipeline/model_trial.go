package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// TrialToday is how a trial of models names the model that reads today, the
// one the others are compared with.
const TrialToday = "today"

const (
	// trialProbes is how many of a model's first requests decide whether it
	// can answer in the schema at all.
	trialProbes = 3
	// trialWait is the longest wait for one answer, further tries included.
	trialWait = 12 * time.Minute
	// trialOut is the answer expected for a text, in tokens, on the high side.
	trialOut = 200
)

// ModelWay is one model on trial, and how it is asked.
type ModelWay struct {
	// Model is its name at the provider; TrialToday is today's, as its
	// route asks it.
	Model string
	// Effort goes along as reasoning_effort ("" leaves it out). NoThink is
	// the other way to say that it shouldn't think, in the chat template.
	Effort  string
	NoThink bool
	// Free asks without an enforced schema: the schema stands in the
	// instructions.
	Free bool
	// Texts is how many texts it reads, in whole requests (0: all).
	Texts int
}

// ParseModelWay reads MODEL[@EFFORT][:TEXTS], such as
// "moonshotai/Kimi-K2.6@none:300". The effort "nothink" stands for NoThink.
func ParseModelWay(s string) (ModelWay, error) {
	w := ModelWay{}
	name, n, some := strings.Cut(strings.TrimSpace(s), ":")
	if some {
		var err error
		if w.Texts, err = strconv.Atoi(n); err != nil || w.Texts < 1 {
			return w, fmt.Errorf("model %q: after the colon comes how many texts it reads", s)
		}
	}
	w.Model, w.Effort, _ = strings.Cut(name, "@")
	if w.Effort == "nothink" {
		w.Effort, w.NoThink = "", true
	}
	if w.Model == "" || w.Model == TrialToday {
		return w, fmt.Errorf("model %q: want MODEL[@EFFORT][:TEXTS]", s)
	}
	return w, nil
}

// Name is how the trial's tables and its report call the way.
func (w ModelWay) Name() string {
	n := w.Model
	switch {
	case w.NoThink:
		n += "@nothink"
	case w.Effort != "":
		n += "@" + w.Effort
	}
	if w.Free {
		n += " (free)"
	}
	return n
}

// ModelTrial has several models read the same texts, today's twice. The
// requests are production's own, grouped and masked the same way, and the
// answers go through the same checks. What the models read is kept in the
// trial's tables alone. What it costs isn't part of the day's budget: the
// trial has its own limit, over all its runs.
type ModelTrial struct {
	P *Pipeline
	// Others answers for every model but today's.
	Others provider.Provider
	Run    string
	// MaxUSD ends the trial once all runs together have cost this much.
	MaxUSD      float64
	Temperature float64

	mu    sync.Mutex
	spent float64 // answered requests, and those under way at their estimate
}

// ErrTrialSpent: the trial's money is used up.
var ErrTrialSpent = errors.New("the trial's money is used up")

// TrialSample says which texts a new run reads: so many of each platform, on
// each route.
type TrialSample struct {
	Comments, Posts int
	PerPost         int
	Since           time.Time
	Seed            uint64
}

// trialGroup is one request's texts.
type trialGroup struct {
	group
	request int
}

// Plan draws the run's texts, or finds those it has, and returns them as
// requests, without the texts that are gone since.
func (t *ModelTrial) Plan(ctx context.Context, c TrialSample) ([]trialGroup, error) {
	texts, err := t.P.Store.TrialTexts(ctx, t.Run)
	if err != nil {
		return nil, err
	}
	if len(texts) == 0 {
		if texts, err = t.draw(ctx, c); err != nil {
			return nil, err
		}
		if len(texts) == 0 {
			return nil, errors.New("no text to read: the AI read none that were published since then")
		}
		if err := t.P.Store.SaveTrialTexts(ctx, t.Run, texts); err != nil {
			return nil, err
		}
		if texts, err = t.P.Store.TrialTexts(ctx, t.Run); err != nil {
			return nil, err
		}
	}
	items, err := t.P.Store.TrialItems(ctx, texts)
	if err != nil {
		return nil, err
	}
	var out []trialGroup
	for _, x := range texts {
		it, ok := items[x.ContentID]
		if !ok {
			continue
		}
		if n := len(out); n == 0 || out[n-1].request != x.Request {
			out = append(out, trialGroup{group: group{route: x.Route}, request: x.Request})
		}
		g := &out[len(out)-1]
		g.items = append(g.items, it)
	}
	return out, nil
}

// draw picks the texts and packs them as the routes do. The requests are
// numbered at random, so a model that reads only some of them gets every
// kind; so are the texts, for the reader's page.
func (t *ModelTrial) draw(ctx context.Context, c TrialSample) ([]store.TrialText, error) {
	var groups []group
	for _, r := range []struct {
		route string
		n     int
	}{{core.RouteComment, c.Comments}, {core.RoutePost, c.Posts}} {
		if r.n <= 0 {
			continue
		}
		items, err := t.P.Store.SampleTextsEvenly(ctx, r.route, c.Since, r.n, c.PerPost, c.Seed)
		if err != nil {
			return nil, err
		}
		cs := make([]store.Claimed, len(items))
		for i, it := range items {
			cs[i] = store.Claimed{Item: it, Route: r.route, Priority: core.PriorityNormal}
		}
		groups = append(groups, t.P.Groups(ctx, r.route, cs)...)
	}
	rnd := rand.New(rand.NewPCG(c.Seed, 1)) // #nosec G404 -- a sample's order
	rnd.Shuffle(len(groups), func(i, j int) { groups[i], groups[j] = groups[j], groups[i] })
	var out []store.TrialText
	for i, g := range groups {
		hashes := make([][]byte, len(g.items))
		for j := range g.items {
			hashes[j] = g.items[j].InputHash()
		}
		// The same text twice has one answer (dedup.go): it counts once.
		for j, lead := range leaders(g.route, g.items, hashes) {
			if lead == j {
				out = append(out, store.TrialText{ContentID: g.items[j].ContentID, CreatedAt: g.items[j].CreatedAt, Route: g.route, Request: i + 1})
			}
		}
	}
	for i, place := range rnd.Perm(len(out)) {
		out[i].Place = place + 1
	}
	return out, nil
}

// some are the first requests that hold n texts together (0: all).
func some(groups []trialGroup, n int) []trialGroup {
	if n <= 0 {
		return groups
	}
	texts := 0
	for i, g := range groups {
		if texts += len(g.items); texts >= n {
			return groups[:i+1]
		}
	}
	return groups
}

// passes is how often a way reads the texts: today's model twice, to see how
// far two equal readings differ.
func (w ModelWay) passes() int {
	if w.Model == TrialToday {
		return 2
	}
	return 1
}

// Expected is what the requests not yet answered will cost, without help
// from a server's cache, and what every run has cost so far.
func (t *ModelTrial) Expected(ctx context.Context, ways []ModelWay, groups []trialGroup) (usd, spent float64, err error) {
	done, err := t.answered(ctx)
	if err != nil {
		return 0, 0, err
	}
	for _, w := range ways {
		for pass := 1; pass <= w.passes(); pass++ {
			for _, g := range some(groups, w.Texts) {
				if _, ok := done[trialKey{w.Name(), pass, g.request}]; ok {
					continue
				}
				req, _, err := t.request(ctx, w, g)
				if err != nil {
					return 0, 0, err
				}
				usd += t.expected(req, len(g.items))
			}
		}
	}
	spent, err = t.P.Store.TrialSpend(ctx)
	return usd, spent, err
}

func (t *ModelTrial) expected(req provider.Request, texts int) float64 {
	schema, _ := json.Marshal(req.Schema)
	return t.P.Pricing.Estimate(req.Model, len(req.System)+len(schema), len(req.User), 0, trialOut*texts, false).MissUSD
}

type trialKey struct {
	way           string
	pass, request int
}

// answered are the run's requests that need no further try, by outcome.
func (t *ModelTrial) answered(ctx context.Context) (map[trialKey]string, error) {
	rs, err := t.P.Store.TrialRequests(ctx, t.Run)
	if err != nil {
		return nil, err
	}
	out := map[trialKey]string{}
	for _, r := range rs {
		if r.Outcome != store.TrialError {
			out[trialKey{r.Way, r.Pass, r.Request}] = r.Outcome
		}
	}
	return out, nil
}

// Ask has every model read the requests, all models side by side. It goes on
// where a run stopped. It returns ErrTrialSpent when the money is used up;
// what was answered until then is kept.
func (t *ModelTrial) Ask(ctx context.Context, ways []ModelWay, groups []trialGroup) error {
	var err error
	if t.spent, err = t.P.Store.TrialSpend(ctx); err != nil {
		return err
	}
	done, err := t.answered(ctx)
	if err != nil {
		return err
	}
	errs := make([]error, len(ways))
	var wg sync.WaitGroup
	for i, w := range ways {
		wg.Go(func() {
			for pass := 1; pass <= w.passes() && errs[i] == nil; pass++ {
				errs[i] = t.read(ctx, w, pass, some(groups, w.Texts), done)
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// read has one model read the requests once. A model that can't give its
// first answers in the schema is asked without it from then on: that it
// can't is a result, and stays in the report.
func (t *ModelTrial) read(ctx context.Context, w ModelWay, pass int, groups []trialGroup, done map[trialKey]string) error {
	outcomes := make([]string, len(groups))
	ask := func(i int) error {
		o, ok := done[trialKey{w.Name(), pass, groups[i].request}]
		if !ok {
			var err error
			if o, err = t.ask(ctx, w, pass, groups[i]); err != nil {
				return err
			}
		}
		outcomes[i] = o
		return nil
	}
	first := min(trialProbes, len(groups))
	if err := sideBySide(first, ask); err != nil {
		return err
	}
	if w.Model != TrialToday && !slices.Contains(outcomes[:first], store.TrialOK) {
		switch {
		case slices.Contains(outcomes[:first], store.TrialError):
			slog.Warn("analysis: a model on trial doesn't answer, left out for now", "model", w.Name())
			return nil
		case !w.Free:
			slog.Warn("analysis: a model on trial can't answer in the schema, asked without it", "model", w.Name(), "outcomes", outcomes[:first])
			w.Free = true
			return t.read(ctx, w, pass, groups, done)
		default:
			slog.Warn("analysis: a model on trial can't answer without the schema either", "model", w.Name(), "outcomes", outcomes[:first])
			return nil
		}
	}
	return sideBySide(len(groups)-first, func(i int) error { return ask(first + i) })
}

// sideBySide runs fn for 0 to n-1, several at once, and stops at an error.
func sideBySide(n int, fn func(int) error) error {
	next := make(chan int, n)
	for i := range n {
		next <- i
	}
	close(next)
	var wg sync.WaitGroup
	errs := make([]error, comparers)
	for c := range comparers {
		wg.Go(func() {
			for i := range next {
				if errs[c] = fn(i); errs[c] != nil {
					return
				}
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// request builds a request as production does, for the way's model. want are
// the places an answer is asked for.
func (t *ModelTrial) request(ctx context.Context, w ModelWay, g trialGroup) (req provider.Request, want []int, err error) {
	model := w.Model
	if model == TrialToday {
		model = t.P.Cfg.Routes[g.route].Model
	}
	b, err := t.P.build(ctx, g.group, model)
	if err != nil {
		return req, nil, err
	}
	for i, lead := range leaders(g.route, g.items, b.hashes) {
		if lead == i {
			want = append(want, i)
		}
	}
	req = b.req
	req.ID = uuid.NewString()
	if w.Model == TrialToday {
		return req, want, nil
	}
	req.Effort, req.Thinking, req.NoThink, req.Temperature = w.Effort, "", w.NoThink, &t.Temperature
	if w.Free {
		// The topic IDs stand in the instructions already.
		schema, err := json.Marshal(prompt.TextSchema(t.P.Taxonomy(), g.route == core.RoutePost, prompt.TopicIDsNone))
		if err != nil {
			return req, nil, err
		}
		req.System += "\n\nAnswer with one JSON object and nothing else. It follows this JSON schema:\n" + string(schema)
		req.Schema, req.JSONObject = nil, true
	}
	return req, want, nil
}

// take sets the money for a request aside, if there is enough.
func (t *ModelTrial) take(usd float64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.spent+usd > t.MaxUSD {
		return false
	}
	t.spent += usd
	return true
}

// ask sends one request and keeps what came of it.
func (t *ModelTrial) ask(ctx context.Context, w ModelWay, pass int, g trialGroup) (string, error) {
	req, want, err := t.request(ctx, w, g)
	if err != nil {
		return "", err
	}
	aside := t.expected(req, len(g.items))
	if !t.take(aside) {
		return "", ErrTrialSpent
	}
	r := store.TrialRequest{Way: w.Name(), Pass: pass, Request: g.request, Model: req.Model, Texts: len(want)}
	defer func() {
		t.mu.Lock()
		t.spent += r.CostUSD - aside
		t.mu.Unlock()
	}()
	actx, cancel := context.WithTimeout(ctx, trialWait)
	defer cancel()
	start := time.Now()
	var resp *provider.Response
	if w.Model == TrialToday {
		resp, err = t.P.Providers.Complete(actx, t.P.Cfg.Routes[g.route].Provider, req)
	} else {
		resp, err = t.Others.Complete(actx, req)
	}
	r.LatencyMS = time.Since(start).Milliseconds()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	readings := map[string]core.Result{}
	if err != nil {
		r.Outcome, r.Error = store.TrialError, trialReason(err)
		if pe := (*provider.Error)(nil); errors.As(err, &pe) && slices.Contains([]int{400, 413, 422}, pe.Status) {
			r.Outcome = store.TrialRejected
		}
		slog.Warn("analysis: a request to a model on trial failed", "model", r.Way, "outcome", r.Outcome)
	} else {
		r.Input, r.Cached, r.Output, r.Thinking = resp.Usage.InputTokens+resp.Usage.CacheWriteTokens, resp.Usage.CacheReadTokens, resp.Usage.OutputTokens, resp.ThinkingTokens
		if r.CostUSD = resp.CostUSD; r.CostUSD == 0 {
			r.CostUSD = t.P.Pricing.Cost(req.Model, resp.Usage, false)
		}
		r.Outcome = t.parse(resp, want, g, &r, readings)
	}
	return r.Outcome, t.P.Store.SaveTrialRequest(ctx, t.Run, r, readings)
}

// trialReason is why a request failed, without the request: some servers
// repeat what they were sent.
func trialReason(err error) string {
	why, _, _ := strings.Cut(err.Error(), `"input"`)
	why = strings.Map(func(r rune) rune {
		if r < ' ' || r > '~' {
			return -1
		}
		return r
	}, why)
	return why[:min(len(why), 200)]
}

// parse checks an answer as production does and fills in the readings.
func (t *ModelTrial) parse(resp *provider.Response, want []int, g trialGroup, r *store.TrialRequest, readings map[string]core.Result) string {
	switch {
	case resp.Refused:
		return store.TrialRefused
	case resp.Truncated:
		return store.TrialCutShort
	}
	got, _, probs, err := prompt.ParseText(resp.Text, want, t.P.Taxonomy(), t.P.Entities())
	if err != nil || len(got) == 0 {
		return store.TrialInvalid
	}
	r.Answered, r.InvalidTopics = len(got), probs.InvalidTopics
	for i, res := range got {
		readings[g.items[i].ContentID] = res
	}
	return store.TrialOK
}
