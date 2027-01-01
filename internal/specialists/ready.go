package specialists

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
)

// Ready-made topic classifiers: open models that say how well a topic fits a
// text, and were never shown one of ours. They run on our own server
// (deploy/topics/server.py); only the vectors that choose the candidates are
// paid for, as the live job's are.

// Ready is their server.
type Ready struct {
	URL  string
	HTTP *http.Client
}

// The kinds of model it has (see the server).
const (
	fitTogether = "together" // a text with all its labels at once
	fitPairs    = "pairs"    // one sentence after the other
	fitFixed    = "fixed"    // answers of its own
)

type readyModel struct {
	Kind    string   `json:"kind"`
	Answers []string `json:"answers"` // of a fixed one
}

// Wait asks for the server's models until it answers, or the time is over.
func (s *Ready) Wait(ctx context.Context, most time.Duration) (map[string]readyModel, error) {
	ctx, stop := context.WithTimeout(ctx, most)
	defer stop()
	for {
		var out struct {
			Models map[string]readyModel `json:"models"`
		}
		err := s.do(ctx, http.MethodGet, "/healthz", nil, &out)
		if err == nil && len(out.Models) == 0 {
			return nil, errors.New("topic classifiers: the server has no model")
		}
		if err == nil {
			return out.Models, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("topic classifiers: the server isn't there after %s: %w", most, err)
		case <-time.After(time.Second):
		}
	}
}

func (s *Ready) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(s.URL, "/")+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := cmp.Or(s.HTTP, http.DefaultClient).Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		// The status alone: an answer may repeat what was sent.
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return json.Unmarshal(b, out)
}

// fit has a model score each text's labels (none for a fixed one), at most
// atOnce of them in one reading (0: all).
func (s *Ready) fit(ctx context.Context, model string, texts []string, labels [][]string, atOnce int) ([][]float64, error) {
	var out struct {
		Scores [][]float64 `json:"scores"`
	}
	if err := s.do(ctx, http.MethodPost, "/v1/fit", map[string]any{"model": model, "texts": texts, "labels": labels, "at_once": atOnce}, &out); err != nil {
		return nil, err
	}
	if len(out.Scores) != len(texts) {
		return nil, fmt.Errorf("%d answers for %d texts", len(out.Scores), len(texts))
	}
	for i, ls := range labels {
		if len(out.Scores[i]) != len(ls) {
			return nil, fmt.Errorf("%d scores for %d labels", len(out.Scores[i]), len(ls))
		}
	}
	return out.Scores, nil
}

// A wording is how a topic is put to a model.
type wording struct {
	name   string
	of     func(topic) string
	atOnce int
}

func arabic(c topic) string { return c.ar }
func twice(c topic) string  { return c.ar + " (" + c.en + ")" }

// learntLabels is how many labels GLiClass was set up for; we ask for more, so
// each wording is also asked in parts.
const learntLabels = 25

var wordings = map[string][]wording{
	fitTogether: {
		{name: "the Arabic name", of: arabic},
		{name: "the Arabic name, in two halves", of: arabic, atOnce: learntLabels},
		{name: "the Arabic name and the English one", of: twice},
		{name: "the Arabic name and the English one, in two halves", of: twice, atOnce: learntLabels},
	},
	fitPairs: {
		{name: "the Arabic name", of: arabic},
		{name: "an Arabic sentence", of: func(c topic) string { return "هذا النص يتحدث عن " + c.ar }},
		// Its makers advise English for every language.
		{name: "an English sentence", of: func(c topic) string { return "This text is about " + c.en + "." }},
	},
}

// Listed is how good the list is that the classifiers choose from: of the
// topics that both of today's readings gave, those that are on it.
type Listed struct {
	Kind        string
	Texts       int
	Each        float64 // topics on the list, a text
	Topics, In  int
	PostUnknown int // comments whose post wasn't read: only the nearest topics
}

// ReadyMade has the server's models choose among each text's nearest topics
// and its post's, and the fixed ones name its area.
func (t *Trial) ReadyMade(ctx context.Context, s *Ready, models map[string]readyModel, texts []Text) (*Report, error) {
	tax := t.P.Taxonomy()
	r := &Report{Topics: len(topicList(tax)), Names: t.P.Entities().Len()}
	kinds := groups(texts)
	for _, g := range kinds {
		r.Today = append(r.Today, asToday(g.kind, g.of(texts))...)
	}
	near, err := t.nearest(ctx, vectorWays[:1], texts, r)
	if err != nil {
		return r, err
	}
	list := make([][]string, len(texts)) // the nearest first, then the post's
	for i, x := range texts {
		list[i] = slices.Clone(near[i])
		for _, id := range x.Post {
			if id != other && !slices.Contains(list[i], id) {
				list[i] = append(list[i], id)
			}
		}
	}
	for _, g := range kinds {
		r.Listed = append(r.Listed, listed(g, texts, list))
	}
	for _, name := range slices.Sorted(maps.Keys(models)) {
		m, err := models[name], error(nil)
		if m.Kind == fitFixed {
			err = t.areas(ctx, s, name, m.Answers, texts, r)
		}
		for _, w := range wordings[m.Kind] {
			if err == nil {
				err = t.choose(ctx, s, name, m.Kind, w, texts, near, list, r)
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return r, err
			}
			slog.Warn("analysis: a topic classifier on trial gave up", "model", name, "error", err)
			r.Failed = append(r.Failed, name+": "+err.Error())
		}
	}
	return r, nil
}

func listed(g group, texts []Text, list [][]string) Listed {
	l := Listed{Kind: g.kind, Texts: len(g.at)}
	for _, i := range g.at {
		both, _ := given(texts[i])
		l.Topics += len(both)
		l.Each += float64(len(list[i])) / float64(len(g.at))
		for _, id := range list[i] {
			if both[id] {
				l.In++
			}
		}
		if texts[i].Kind == Comments && texts[i].Post == nil {
			l.PostUnknown++
		}
	}
	return l
}

// scored has a model read all texts, each kind apart and the texts of a
// request about as long, and says how long a text of each kind took.
func (s *Ready) scored(ctx context.Context, model string, texts []Text, labels [][]string, atOnce, each int) (scores [][]float64, took map[string]time.Duration, err error) {
	scores, took = make([][]float64, len(texts)), map[string]time.Duration{}
	for _, g := range groups(texts) {
		if g.kind == Nameless { // among the comments
			continue
		}
		at := slices.SortedStableFunc(slices.Values(g.at), func(a, b int) int { return cmp.Compare(len(texts[a].With), len(texts[b].With)) })
		start := time.Now()
		for part := range slices.Chunk(at, each) {
			in, ls := make([]string, len(part)), [][]string(nil)
			for i, n := range part {
				in[i] = cmp.Or(texts[n].With, ".") // nothing may be left of a text without its links
				if labels != nil {
					ls = append(ls, labels[n])
				}
			}
			got, err := s.fit(ctx, model, in, ls, atOnce)
			if err != nil {
				return nil, nil, err
			}
			for i, n := range part {
				scores[n] = got[i]
			}
		}
		took[g.kind] = time.Since(start) / time.Duration(len(at))
	}
	took[Nameless] = took[Comments]
	return scores, took, nil
}

// choose has a model score each text's list in one wording, and holds what the
// rules make of it against today's reading.
func (t *Trial) choose(ctx context.Context, s *Ready, model, kind string, w wording, texts []Text, near, list [][]string, r *Report) error {
	names := map[string]string{}
	for _, c := range topicList(t.P.Taxonomy()) {
		names[c.id] = w.of(c)
	}
	labels := make([][]string, len(texts))
	for i, ids := range list {
		for _, id := range ids {
			labels[i] = append(labels[i], names[id])
		}
	}
	each := 32
	if kind == fitPairs { // a request holds so many times more readings
		each = 8
	}
	scores, took, err := s.scored(ctx, model, texts, labels, w.atOnce, each)
	if err != nil {
		return err
	}
	way := model + ", " + w.name
	for _, g := range groups(texts) {
		of := g.of(texts)
		sc := Scores{Kind: g.kind, Model: way, Texts: len(of), Took: took[g.kind]}
		var yes, no []float64
		for _, i := range g.at {
			both, single := given(texts[i])
			for j, id := range list[i] {
				switch {
				case both[id]:
					yes = append(yes, scores[i][j])
				case !single[id]:
					no = append(no, scores[i][j])
				}
				sc.Pairs++
			}
		}
		sc.Both, sc.None = spread(yes), spread(no)
		r.Scores = append(r.Scores, sc)
		for _, rl := range rules {
			for _, from := range Near {
				// A model that reads all at once would score a shorter list
				// otherwise.
				if kind == fitTogether && from < candidates {
					continue
				}
				x := read(g.kind, way+", "+rl.name, of, func(i int) []string {
					n := g.at[i]
					return rl.pick(shorter(list[n], from, len(near[n])), shorter(scores[n], from, len(near[n])))
				})
				x.From = from
				r.Picked = append(r.Picked, x)
			}
		}
	}
	return nil
}

// shorter keeps the first n of the nearest topics, and the post's after them.
func shorter[T any](xs []T, n, near int) []T {
	return slices.Concat(xs[:min(n, near)], xs[near:])
}

// ofWeb says where the 24 topics of web pages, which a fixed model was made
// for, belong among our areas: written by hand, by their meaning.
var ofWeb = map[string]string{
	"topic_adult_content": "social", "topic_art_design": "entertainment", "topic_crime_law": "security", "topic_education_jobs": "education",
	"topic_electronics_hardware": "technology", "topic_entertainment": "entertainment", "topic_fashion_beauty": "retail",
	"topic_finance_business": "economy", "topic_food_dining": "food", "topic_games": "entertainment", "topic_health": "health",
	"topic_history_geography": "social", "topic_home_hobbies": "retail", "topic_industrial": "economy", "topic_literature": "entertainment",
	"topic_politics": "politics", "topic_religion": "religion", "topic_science_math_technology": "technology", "topic_social_life": "social",
	"topic_software": "technology", "topic_software_development": "technology", "topic_sports_fitness": "sports",
	"topic_transportation": "travel", "topic_travel_tourism": "travel",
}

// areas has a fixed model name each text's topic, and says how often that
// means the right area of ours. What a topic means is counted on one half of
// the texts, and tried on the other; then the other way round. It is counted
// from today's readings, so it serves this measurement alone and isn't kept or
// shown: for use there is the list made by hand.
func (t *Trial) areas(ctx context.Context, s *Ready, model string, answers []string, texts []Text, r *Report) error {
	scores, took, err := s.scored(ctx, model, texts, nil, 0, 32)
	if err != nil {
		return err
	}
	topics := make([]string, len(texts))
	for i, sc := range scores {
		if len(sc) != len(answers) {
			return fmt.Errorf("%d scores for %d answers", len(sc), len(answers))
		}
		best := -1
		for j, a := range answers {
			if strings.HasPrefix(a, "topic_") && (best < 0 || sc[j] > sc[best]) { // the others are kinds of page
				best = j
			}
		}
		if best < 0 {
			return errors.New("it names no topic")
		}
		topics[i] = answers[best]
	}
	// Texts read together aren't independent: a request stays in one half.
	half := func(x Text) int { return x.Request % 2 }
	var means [2]map[string]string
	var usual [2]string
	for h := range means {
		count, all := map[string]map[string]int{}, map[string]int{}
		for i, x := range texts {
			if half(x) == h {
				continue
			}
			for _, a := range areasOf(x.First.Topics) {
				if count[topics[i]] == nil {
					count[topics[i]] = map[string]int{}
				}
				count[topics[i]][a]++
				all[a]++
			}
		}
		means[h], usual[h] = map[string]string{}, mostOf(all)
		for topic, n := range count {
			means[h][topic] = mostOf(n)
		}
	}
	tax := t.P.Taxonomy()
	for _, g := range groups(texts) {
		of := g.of(texts)
		add := func(way string, area func(i int) string) {
			r.Areas = append(r.Areas, read(g.kind, way, of, func(i int) []string { return []string{area(g.at[i])} }))
		}
		add("always the most frequent area", func(i int) string { return usual[half(texts[i])] })
		add(model+", learnt on the other half", func(i int) string { return cmp.Or(means[half(texts[i])][topics[i]], usual[half(texts[i])]) })
		add(model+", by a list made by hand", func(i int) string { return known(tax, ofWeb[topics[i]]) })
		r.Scores = append(r.Scores, Scores{Kind: g.kind, Model: model, Texts: len(of), Took: took[g.kind]})
	}
	return nil
}

func known(tax *taxonomy.Taxonomy, area string) string {
	if tax.Valid(area) {
		return area
	}
	return other
}

// areasOf are the areas of topics, each once; of none, "other".
func areasOf(ids []string) (out []string) {
	for _, id := range ids {
		if a, _, _ := strings.Cut(id, "."); !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	if len(out) == 0 {
		out = []string{other}
	}
	return out
}

// mostOf is the most frequent; of several, the first by name.
func mostOf(n map[string]int) string {
	best := ""
	for _, k := range slices.Sorted(maps.Keys(n)) {
		if best == "" || n[k] > n[best] {
			best = k
		}
	}
	return best
}
