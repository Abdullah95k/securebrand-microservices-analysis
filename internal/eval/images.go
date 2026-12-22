package eval

import (
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// YardstickNote goes with every comparison against today's model instead of
// people's labels (the owner's D-108).
const YardstickNote = "Agreement with %[1]s can't show that a model is better than %[1]s, or where %[1]s is wrong."

// ImagePair is one image read by today's model (Reference) and by another
// (Other; nil unless Outcome is "ok").
type ImagePair struct {
	Kind      string
	Outcome   string
	LatencyMS int64
	Reference *core.MediaResult
	Other     *core.MediaResult
}

// ImageAgreement says how far the other model's answers agree with today's.
type ImageAgreement struct {
	Images, Answered int
	Outcomes         map[string]int
	// Sentiment: the share of images with the same one, its 95% interval,
	// and macro F1, which a model that always says "neutral" can't raise.
	Sentiment, SentimentF1 float64
	SentimentCI            [2]float64
	// People: the same answer to "is anyone in the picture?".
	People float64
	// Today's answers are the ones to find: R is the share of them that
	// the other model gave too, P the share of its own that today's gave.
	Logos, Entities, Topics, Words PRF
	// Text: images where one of the two read any text; TextBoth: both did.
	Text, TextBoth int
	// Rare: findings that matter and are seldom there (ads, legal flags,
	// screenshots, news cards).
	Rare map[string]PRF
	// LatencyMS: the median and the slowest tenth, of answers in time.
	LatencyMS [2]int64
}

// CompareImages scores the pairs. Images without an answer count only in
// Outcomes.
func CompareImages(pairs []ImagePair) ImageAgreement {
	a := ImageAgreement{Images: len(pairs), Outcomes: map[string]int{}, Rare: map[string]PRF{}}
	var sentRef, sentOther []string
	var logos, ents, topics, words [3]int
	rare := map[string]*[3]int{}
	same := 0
	var took []int64
	for _, p := range pairs {
		a.Outcomes[p.Outcome]++
		if p.Other == nil || p.Reference == nil {
			continue
		}
		a.Answered++
		r, o := p.Reference, p.Other
		took = append(took, p.LatencyMS)
		sentRef, sentOther = append(sentRef, r.Sentiment), append(sentOther, o.Sentiment)
		if (r.PeopleCount > 0) == (o.PeopleCount > 0) {
			same++
		}
		setCounts(logoKeys(r.Logos), logoKeys(o.Logos), &logos)
		setCounts(entityKeys(r.Entities), entityKeys(o.Entities), &ents)
		setCounts(r.Topics, o.Topics, &topics)
		rw, ow := wordCounts(r.TextInImage), wordCounts(o.TextInImage)
		if len(rw) > 0 || len(ow) > 0 {
			a.Text++
			if len(rw) > 0 && len(ow) > 0 {
				a.TextBoth++
			}
		}
		for w, n := range rw {
			both := min(n, ow[w])
			words[0], words[2] = words[0]+both, words[2]+n-both
		}
		for w, n := range ow {
			words[1] += n - min(n, rw[w])
		}
		want, got := rareFindings(r), rareFindings(o)
		for _, f := range append(append([]string{}, want...), got...) {
			if rare[f] == nil {
				rare[f] = new([3]int)
			}
		}
		for f, c := range rare {
			setCounts(only(want, f), only(got, f), c)
		}
	}
	a.Logos, a.Entities = prf(logos[0], logos[1], logos[2]), prf(ents[0], ents[1], ents[2])
	a.Topics, a.Words = prf(topics[0], topics[1], topics[2]), prf(words[0], words[1], words[2])
	for f, c := range rare {
		a.Rare[f] = prf(c[0], c[1], c[2])
	}
	if a.Answered == 0 {
		return a
	}
	a.People = float64(same) / float64(a.Answered)
	a.Sentiment, a.SentimentF1 = Accuracy(sentRef, sentOther), MacroF1(sentRef, sentOther)
	a.SentimentCI[0], a.SentimentCI[1] = Bootstrap(sentRef, sentOther, Accuracy, 2000)
	sort.Slice(took, func(i, j int) bool { return took[i] < took[j] })
	a.LatencyMS = [2]int64{took[len(took)/2], took[len(took)*9/10]}
	return a
}

func only(xs []string, x string) []string {
	for _, y := range xs {
		if x == y {
			return []string{x}
		}
	}
	return nil
}

func rareFindings(r *core.MediaResult) []string {
	var fs []string
	if r.AdType != "" {
		fs = append(fs, "ad: "+r.AdType)
	}
	for _, l := range r.Legal {
		fs = append(fs, "legal: "+l)
	}
	if r.Screenshot != nil {
		fs = append(fs, "screenshot: "+r.Screenshot.Kind)
	}
	if r.NewsCard != nil {
		fs = append(fs, "news card: "+r.NewsCard.Kind)
	}
	return fs
}

func logoKeys(ls []core.Logo) (ks []string) {
	for _, l := range ls {
		ks = append(ks, entityKey(l.ID, "logo", l.Name))
	}
	return ks
}

func entityKeys(es []core.Entity) (ks []string) {
	for _, e := range es {
		ks = append(ks, entityKey(e.ID, e.Type, e.Name))
	}
	return ks
}

// wordCounts counts the words of a text, spelling differences aside. Their
// order doesn't matter: two models read a picture's parts in another order.
func wordCounts(text string) map[string]int {
	m := map[string]int{}
	for _, w := range strings.Fields(textnorm.Normalize(text)) {
		m[w]++
	}
	return m
}

// WriteImageReport prints the comparison of one model with today's as
// Markdown: counts and scores only, never what a picture shows or says.
func WriteImageReport(w io.Writer, model, reference string, pairs []ImagePair) error {
	a := CompareImages(pairs)
	var b strings.Builder
	p := func(format string, args ...any) { fmt.Fprintf(&b, format, args...) }
	p("## %s compared with %s\n\n", model, reference)
	p("**"+YardstickNote+"**\n\n", reference)
	p("%d images, %d answered.", a.Images, a.Answered)
	for _, o := range keys(a.Outcomes) {
		if o != "ok" {
			p(" %s: %d.", o, a.Outcomes[o])
		}
	}
	p("\n")
	if a.Answered == 0 {
		_, err := io.WriteString(w, b.String())
		return err
	}
	p("Time for one image: %.1f s in the middle, %.1f s for the slowest tenth.\n\n", float64(a.LatencyMS[0])/1000, float64(a.LatencyMS[1])/1000)
	p("| Field | Agreement |\n|---|---|\n")
	p("| Same sentiment | %.1f%% (%.1f to %.1f) |\n", 100*a.Sentiment, 100*a.SentimentCI[0], 100*a.SentimentCI[1])
	p("| Sentiment, macro F1 | %.1f%% |\n", 100*a.SentimentF1)
	p("| People in the picture, or none | %.1f%% |\n\n", 100*a.People)
	p("| Found in the image | %s found | Also found by %s | Found only by %s | F1 |\n|---|---|---|---|---|\n", reference, model, model)
	row := func(name string, s PRF) {
		if s.TP+s.FN == 0 {
			p("| %s | 0 | – | %d | – |\n", name, s.FP)
			return
		}
		p("| %s | %d | %d (%.1f%%) | %d | %.1f%% |\n", name, s.TP+s.FN, s.TP, 100*s.R, s.FP, 100*s.F1)
	}
	row("Words of the text", a.Words)
	row("Logos", a.Logos)
	row("Names (companies, people, places)", a.Entities)
	row("Topics", a.Topics)
	p("\nText: %d images where either model read some, %d where both did.\n", a.Text, a.TextBoth)
	if len(a.Rare) > 0 {
		p("\nRare findings, by count: a model that never reports them can still agree on almost every image.\n\n")
		p("| Finding | %s | Both | Only %s |\n|---|---|---|---|\n", reference, model)
		for _, f := range keys(a.Rare) {
			s := a.Rare[f]
			p("| %s | %d | %d | %d |\n", f, s.TP+s.FN, s.TP, s.FP)
		}
	}
	byKind := map[string][]ImagePair{}
	for _, x := range pairs {
		byKind[x.Kind] = append(byKind[x.Kind], x)
	}
	if len(byKind) > 1 {
		p("\n| Kind of image | Images | Answered | Same sentiment | Words also read |\n|---|---|---|---|---|\n")
		for _, k := range keys(byKind) {
			s := CompareImages(byKind[k])
			p("| %s | %d | %d | %.1f%% | %.1f%% |\n", k, s.Images, s.Answered, 100*s.Sentiment, 100*s.Words.R)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func keys[T any](m map[string]T) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}
