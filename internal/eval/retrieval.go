package eval

import (
	"context"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"sort"
	"time"
)

// What a person says of a Pair's two texts.
const (
	SameStory = "story"     // the same event, announcement or rumour
	SameTopic = "topic"     // the same subject, not the same event
	Different = "different" // neither
)

// Pair is two texts and whether they belong together, judged by a person.
type Pair struct {
	ID   string `json:"id"`
	A    string `json:"a"`
	B    string `json:"b"`
	Same string `json:"same"`
}

// Embedder turns texts into vectors, one per text, in order, and says how
// many tokens it was billed for (embed.Client, embed.OpenAI).
type Embedder interface {
	Embed(ctx context.Context, texts []string) ([][]float32, int, error)
}

// RetrievalScores is one embedding model's result on the pairs.
type RetrievalScores struct {
	Model                string
	Dims                 int
	Story, Topic, Others int // pairs of each kind
	StoryAUC, TopicAUC   float64
	StoryAUCCI           [2]float64
	GroupF1              PRF
	Threshold            float64
	Queries              int
	Recall1, Recall10    float64
	MRR                  float64
	Texts, Tokens        int
	TextsPerSecond       float64
}

// Retrieval embeds every pair and scores the vectors two ways:
//   - telling same-story pairs from the rest, and same-topic or -story pairs
//     from different ones: the area under the ROC curve (the chance that a
//     pair that belongs together is closer than one that doesn't), and the
//     best grouping F1, with the threshold chosen on one half of the pairs
//     and scored on the other;
//   - search: for each same-story pair, where B comes among all the pairs'
//     Bs when they are ranked by closeness to A.
//
// queryPrefix goes before A in the search, for models that want an
// instruction with the question only.
func Retrieval(ctx context.Context, model string, e Embedder, pairs []Pair, queryPrefix string, batch int) (RetrievalScores, error) {
	s := RetrievalScores{Model: model}
	index := map[string]int{}
	var texts []string
	add := func(t string) {
		if _, ok := index[t]; !ok {
			index[t] = len(texts)
			texts = append(texts, t)
		}
	}
	for _, p := range pairs {
		switch p.Same {
		case SameStory:
			s.Story++
		case SameTopic:
			s.Topic++
		case Different:
			s.Others++
		default:
			return s, fmt.Errorf("pair %s: same is %q, want %s, %s or %s", p.ID, p.Same, SameStory, SameTopic, Different)
		}
		if p.A == "" || p.B == "" {
			return s, fmt.Errorf("pair %s: an empty text", p.ID)
		}
		add(p.A)
		add(p.B)
		if p.Same == SameStory && queryPrefix != "" {
			add(queryPrefix + p.A)
		}
	}
	if s.Story == 0 || s.Topic+s.Others == 0 {
		return s, fmt.Errorf("%d same-story pairs and %d others: both kinds are needed", s.Story, s.Topic+s.Others)
	}
	vecs := make([][]float32, 0, len(texts))
	start := time.Now()
	for i := 0; i < len(texts); i += max(batch, 1) {
		v, tokens, err := e.Embed(ctx, texts[i:min(i+max(batch, 1), len(texts))])
		if err != nil {
			return s, err
		}
		vecs = append(vecs, v...)
		s.Tokens += tokens
	}
	if len(vecs) != len(texts) {
		return s, fmt.Errorf("%d vectors for %d texts", len(vecs), len(texts))
	}
	s.Texts, s.Dims = len(texts), len(vecs[0])
	s.TextsPerSecond = float64(len(texts)) / time.Since(start).Seconds()
	vec := func(t string) []float32 { return vecs[index[t]] }

	sims := make([]float64, len(pairs))
	story, topic := make([]bool, len(pairs)), make([]bool, len(pairs))
	for i, p := range pairs {
		sims[i] = cosine(vec(p.A), vec(p.B))
		story[i], topic[i] = p.Same == SameStory, p.Same != Different
	}
	s.StoryAUC, s.TopicAUC = auc(sims, story), auc(sims, topic)
	s.StoryAUCCI = aucCI(sims, story, 500)
	s.GroupF1, s.Threshold = groupF1(sims, story)

	// Search among the distinct Bs.
	var docs []string
	seen := map[string]bool{}
	for _, p := range pairs {
		if !seen[p.B] {
			seen[p.B] = true
			docs = append(docs, p.B)
		}
	}
	for _, p := range pairs {
		if p.Same != SameStory {
			continue
		}
		q := vec(p.A)
		if queryPrefix != "" {
			q = vec(queryPrefix + p.A)
		}
		want, rank := cosine(q, vec(p.B)), 1
		for _, d := range docs {
			// A itself can be another pair's B: it isn't an answer.
			if d != p.B && d != p.A && cosine(q, vec(d)) > want {
				rank++
			}
		}
		s.Queries++
		if rank == 1 {
			s.Recall1++
		}
		if rank <= 10 {
			s.Recall10++
		}
		s.MRR += 1 / float64(rank)
	}
	n := float64(s.Queries)
	s.Recall1, s.Recall10, s.MRR = s.Recall1/n, s.Recall10/n, s.MRR/n
	return s, nil
}

func cosine(a, b []float32) float64 {
	var ab, aa, bb float64
	for i := range min(len(a), len(b)) {
		x, y := float64(a[i]), float64(b[i])
		ab, aa, bb = ab+x*y, aa+x*x, bb+y*y
	}
	if aa == 0 || bb == 0 {
		return 0
	}
	return ab / math.Sqrt(aa*bb)
}

// auc is the chance that a random positive scores above a random negative,
// ties counting half (the area under the ROC curve). 0.5 without both kinds.
func auc(scores []float64, pos []bool) float64 {
	idx := make([]int, len(scores))
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(i, j int) bool { return scores[idx[i]] < scores[idx[j]] })
	var ranks float64
	np := 0
	for i := 0; i < len(idx); {
		j := i
		for j < len(idx) && scores[idx[j]] == scores[idx[i]] {
			j++
		}
		mean := float64(i+j+1) / 2 // ranks from 1, ties share their mean
		for k := i; k < j; k++ {
			if pos[idx[k]] {
				ranks += mean
				np++
			}
		}
		i = j
	}
	nn := len(scores) - np
	if np == 0 || nn == 0 {
		return 0.5
	}
	return (ranks - float64(np)*float64(np+1)/2) / (float64(np) * float64(nn))
}

func aucCI(scores []float64, pos []bool, n int) [2]float64 {
	r := rand.New(rand.NewPCG(42, 7))
	vals := make([]float64, n)
	s, p := make([]float64, len(scores)), make([]bool, len(pos))
	for k := range vals {
		for i := range scores {
			j := r.IntN(len(scores))
			s[i], p[i] = scores[j], pos[j]
		}
		vals[k] = auc(s, p)
	}
	sort.Float64s(vals)
	return [2]float64{vals[int(0.025*float64(n))], vals[int(0.975*float64(n))]}
}

// groupF1 groups pairs at or above a threshold. The threshold comes from
// one random half of the pairs (fixed seed) and is scored on the other half,
// both ways round, so it isn't fitted to what it is scored on. The
// threshold returned is the mean of the two.
func groupF1(scores []float64, pos []bool) (PRF, float64) {
	s, p := make([]float64, len(scores)), make([]bool, len(pos))
	for i, j := range rand.New(rand.NewPCG(42, 7)).Perm(len(scores)) {
		s[i], p[i] = scores[j], pos[j]
	}
	scores, pos = s, p
	tp, fp, fn, sum := 0, 0, 0, 0.0
	for half := range 2 {
		var ts []float64
		for i := half; i < len(scores); i += 2 {
			ts = append(ts, scores[i])
		}
		sort.Float64s(ts)
		best, at := -1.0, 1.0
		for k, t := range ts {
			var c [3]int
			for i := half; i < len(scores); i += 2 {
				count(&c, scores[i] >= t, pos[i])
			}
			// Halfway to the next pair below, not on this one: the other
			// half's closest call won't fall on the same value.
			if f := prf(c[0], c[1], c[2]).F1; f > best {
				best, at = f, (t+ts[max(k-1, 0)])/2
			}
		}
		var c [3]int
		for i := 1 - half; i < len(scores); i += 2 {
			count(&c, scores[i] >= at, pos[i])
		}
		tp, fp, fn, sum = tp+c[0], fp+c[1], fn+c[2], sum+at
	}
	return prf(tp, fp, fn), sum / 2
}

func count(c *[3]int, said, is bool) {
	switch {
	case said && is:
		c[0]++
	case said:
		c[1]++
	case is:
		c[2]++
	}
}

// WriteRetrievalReport prints the comparison as a Markdown table.
func WriteRetrievalReport(w io.Writer, scores []RetrievalScores) {
	pct := func(x float64) string { return fmt.Sprintf("%.1f", 100*x) }
	_, _ = fmt.Fprintln(w, "| Model | Values | Same story / topic / different | Same story AUC (95% CI) | Same topic AUC | Grouping F1 (threshold) | Search: first / in first 10 % | MRR | Texts / s | Tokens billed |")
	_, _ = fmt.Fprintln(w, "|---|---|---|---|---|---|---|---|---|---|")
	for _, s := range scores {
		_, _ = fmt.Fprintf(w, "| %s | %d | %d / %d / %d | %s (%s–%s) | %s | %s (%.2f) | %s / %s | %.3f | %.1f | %d |\n", s.Model, s.Dims,
			s.Story, s.Topic, s.Others, pct(s.StoryAUC), pct(s.StoryAUCCI[0]), pct(s.StoryAUCCI[1]), pct(s.TopicAUC),
			pct(s.GroupF1.F1), s.Threshold, pct(s.Recall1), pct(s.Recall10), s.MRR, s.TextsPerSecond, s.Tokens)
	}
}
