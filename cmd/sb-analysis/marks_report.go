package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/marks"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// marksReader is one reading of a run's comments, measured against a person.
type marksReader struct {
	name     string
	readings map[string]core.Result
}

// marksReaders are the run's readings: what the service had read, today's
// model asked again (twice), then the other models.
func marksReaders(rs []store.TrialReading) []marksReader {
	by := byWay(rs)
	rank := func(k trialPass) int {
		switch k.way {
		case store.TrialStored:
			return 0
		case pipeline.TrialToday:
			return 1
		}
		return 2
	}
	keys := slices.SortedFunc(maps.Keys(by), func(a, b trialPass) int {
		return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(a.way, b.way), cmp.Compare(a.pass, b.pass))
	})
	out := make([]marksReader, len(keys))
	for i, k := range keys {
		out[i] = marksReader{k.way, by[k]}
		switch k.way {
		case store.TrialStored:
			out[i].name = "today's model, as stored"
		case pipeline.TrialToday:
			out[i].name = fmt.Sprintf("today's model, asked again (%d)", k.pass)
		}
	}
	return out
}

// marksSigns are the things a person taps beside the mood, and where a
// reading says them. For comments the models call advertising spam, so the
// two count as one. asked is false for every reading of a model that was
// taught other things only (marks classify).
var marksSigns = []struct {
	name   string
	person func(marks.Mark) bool
	model  func(*core.Result) bool
	asked  func(*core.Result) bool
}{
	{"advertising or spam", func(m marks.Mark) bool { return m.Advertising || m.Spam }, func(r *core.Result) bool { return r.Spam || r.AdType != "" },
		func(r *core.Result) bool { return r.Intent != "" }},
	{"insult", func(m marks.Mark) bool { return m.Insult }, func(r *core.Result) bool {
		return r.Hate || r.Harassment || r.Toxicity == "mild" || r.Toxicity == "severe"
	}, func(r *core.Result) bool { return r.Toxicity != "" }},
}

// marksReport prints how often each reading agrees with the person. Counts
// only: never a comment.
func marksReport(ctx context.Context, w io.Writer, st *store.Store, run string) error {
	texts, err := st.TrialTexts(ctx, run)
	if err != nil {
		return err
	}
	given, err := st.PersonMarks(ctx, run)
	if err != nil {
		return err
	}
	readings, err := st.TrialReadings(ctx, run)
	if err != nil {
		return err
	}
	if len(given) == 0 {
		return fmt.Errorf("marks report: no marks kept for %q", run)
	}
	first, second := map[string]marks.Mark{}, map[string]marks.Mark{}
	for _, m := range given {
		if m.Again {
			second[m.ContentID] = m.Mark
		} else {
			first[m.ContentID] = m.Mark
		}
	}
	var same marks.Same
	for id, m := range second {
		if x, ok := first[id]; ok {
			same.Add(x.Mood == m.Mood)
		}
	}
	// The comments whose mood the person could tell.
	var told []store.TrialText
	moods := map[string]int{}
	for _, x := range texts {
		if m, ok := first[x.ContentID]; ok {
			moods[m.Mood]++
			if m.Mood != marks.Unclear {
				told = append(told, x)
			}
		}
	}
	o := &ew{w: w}
	o.printf("run %s: %d of %d comments marked (%s)\n", run, len(first), len(texts), counted(moods))
	o.printf("the person gave the same mood the second time in %d of %d comments: of 100, %s. No model can be expected to agree more.\n", same.Right, same.Of, same)
	o.printf("\nhow often each reads the mood as the person does, of 100 comments, and where that lies 19 times of 20\n")
	readers := marksReaders(readings)
	// right counts a reader's moods among the comments that pass.
	right := func(r marksReader, pass func(store.TrialText) bool) (s marks.Same) {
		for _, x := range told {
			if res, ok := r.readings[x.ContentID]; ok && pass(x) {
				s.Add(res.Sentiment == first[x.ContentID].Mood)
			}
		}
		return s
	}
	plain := func(x store.TrialText) bool { return x.Why == marks.DrawnPlain }
	every := func(store.TrialText) bool { return true }
	t := table(o)
	t.printf("\tcomments\tby chance\tthe harder ones\tall\tsays mixed\t\n")
	for _, r := range readers {
		mixed := 0
		for _, x := range told {
			if res, ok := r.readings[x.ContentID]; ok && res.Sentiment == core.SentimentMixed {
				mixed++
			}
		}
		t.printf("%s\t%d\t%s\t%s\t%s\t%d\t\n", r.name, right(r, every).Of, right(r, plain), right(r, func(x store.TrialText) bool { return !plain(x) }), right(r, every), mixed)
	}
	t.end()
	o.printf("\"by chance\" stands for all comments, the same number from each platform. The harder ones are picked by their wording: short, laughing, \"but\", asking.\n")
	o.printf("\"mixed\" is never right here: the person was asked for the stronger side.\n\nby platform\n")
	split := func(names []string, pass func(name string, x store.TrialText) bool) {
		t := table(o)
		t.printf("\t")
		for _, n := range names {
			t.printf("%s\t", n)
		}
		t.printf("\n")
		for _, r := range readers {
			t.printf("%s\t", r.name)
			for _, n := range names {
				t.printf("%s\t", right(r, func(x store.TrialText) bool { return pass(n, x) }))
			}
			t.printf("\n")
		}
		t.end()
	}
	var sites []string
	for _, p := range trialPlatforms {
		sites = append(sites, p.name)
	}
	split(sites, func(n string, x store.TrialText) bool { return platformName(x.ContentID) == n })
	o.printf("\nby the mood the person gave\n")
	split([]string{"positive", "negative", "neutral"}, func(n string, x store.TrialText) bool { return first[x.ContentID].Mood == n })
	if len(readers) > 1 {
		o.printf("\nbeside %s, on the same comments: so many more right of 100, and the margin\n", readers[0].name)
		t = table(o)
		t.printf("\tby chance\tall\t\n")
		for _, r := range readers[1:] {
			t.printf("%s\t", r.name)
			for _, pass := range []func(store.TrialText) bool{plain, every} {
				var b marks.Beside
				for _, x := range told {
					a, ok1 := readers[0].readings[x.ContentID]
					c, ok2 := r.readings[x.ContentID]
					if ok1 && ok2 && pass(x) {
						b.Add(a.Sentiment == first[x.ContentID].Mood, c.Sentiment == first[x.ContentID].Mood)
					}
				}
				t.printf("%s\t", beside(b))
			}
			t.printf("\n")
		}
		t.end()
	}
	o.printf("\nhow often the person tapped it, and of these the model said it too, then how often only the model did\n")
	t = table(o)
	t.printf("\t")
	for _, s := range marksSigns {
		t.printf("%s\t", s.name)
	}
	t.printf("\n")
	for _, r := range readers {
		t.printf("%s\t", r.name)
		for _, s := range marksSigns {
			n, both, only, asked := 0, 0, 0, false
			for id, m := range first {
				res, ok := r.readings[id]
				if !ok {
					continue
				}
				asked = asked || s.asked(&res)
				switch said := s.model(&res); {
				case s.person(m) && said:
					n, both = n+1, both+1
				case s.person(m):
					n++
				case said:
					only++
				}
			}
			if !asked {
				t.printf("-\t")
				continue
			}
			t.printf("%d: %d, +%d\t", n, both, only)
		}
		t.printf("\n")
	}
	t.end()
	return o.err
}

// beside says a difference in points, and in words what it is worth.
func beside(b marks.Beside) string {
	if b.Of == 0 {
		return "-"
	}
	d, m := b.Points()
	word := "can't tell which is better"
	switch {
	case d-m > 0:
		word = "better"
	case d+m < 0:
		word = "worse"
	}
	return fmt.Sprintf("%+.1f ± %.1f, %s", d, m, word)
}
