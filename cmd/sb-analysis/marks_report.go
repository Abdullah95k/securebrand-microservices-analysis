package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/marks"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// marksReader is one reading of a run's comments, measured against a person.
type marksReader struct {
	name     string
	readings map[string]core.Result
	fields   map[string]bool // what it answers at all
}

// marksReaders are the run's readings: what the service had read, today's
// model asked again (twice), then the other models.
func marksReaders(rs []store.TrialReading) []marksReader {
	by, fields := byWay(rs), map[trialPass]map[string]bool{}
	for _, r := range rs {
		k := trialPass{r.Way, r.Pass}
		if fields[k] == nil {
			fields[k] = map[string]bool{}
		}
		maps.Copy(fields[k], r.Fields)
	}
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
		out[i] = marksReader{k.way, by[k], fields[k]}
		switch k.way {
		case store.TrialStored:
			out[i].name = "today's model, as stored"
		case pipeline.TrialToday:
			out[i].name = fmt.Sprintf("today's model, asked again (%d)", k.pass)
		}
	}
	return out
}

// marksSigns are the things a person says beside the mood, and where a
// reading says them: field is the answer a reader must give to be measured.
// For comments the models call advertising spam, so the two count as one.
// person's second value is false where the person wasn't asked.
var marksSigns = []struct {
	name, field string
	person      func(marks.Mark) (said, asked bool)
	model       func(*core.Result) bool
}{
	{"advertising or spam", "spam", func(m marks.Mark) (bool, bool) { return m.Advertising || m.Spam, true }, func(r *core.Result) bool { return r.Spam || r.AdType != "" }},
	{"insult or hate", "toxicity", func(m marks.Mark) (bool, bool) { return m.Insult || m.Hate != nil && *m.Hate, true }, func(r *core.Result) bool {
		return r.Hate || r.Harassment || r.Toxicity == "mild" || r.Toxicity == "severe"
	}},
	{"hate", "hate", func(m marks.Mark) (bool, bool) { return m.Hate != nil && *m.Hate, m.Hate != nil }, func(r *core.Result) bool { return r.Hate }},
	{"sarcasm", "sarcasm", func(m marks.Mark) (bool, bool) { return m.Sarcasm != nil && *m.Sarcasm, m.Sarcasm != nil }, func(r *core.Result) bool { return r.Sarcasm }},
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
	o.printf("\nhow often the person said it, and of these the model said it too, then how often only the model did\n")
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
				person, told := s.person(m)
				if !ok || !told || !r.fields[s.field] {
					continue
				}
				asked = true
				switch said := s.model(&res); {
				case person && said:
					n, both = n+1, both+1
				case person:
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
	if o.err != nil {
		return o.err
	}
	return marksNames(ctx, o, st, texts, first, second, readers)
}

// marksNames prints which readers see that a comment names someone or
// something, as the person does: those without a name could go to small
// models alone. A private person's name counts as seen where the reading has
// it, though it never keeps the name.
func marksNames(ctx context.Context, o *ew, st *store.Store, texts []store.TrialText, first, second map[string]marks.Mark, readers []marksReader) error {
	var with, without int
	for _, m := range first {
		if m.Names != nil && *m.Names {
			with++
		} else if m.Names != nil {
			without++
		}
	}
	if with+without == 0 {
		return nil
	}
	reg, err := st.LoadRegistry(ctx)
	if err != nil {
		return err
	}
	items, err := st.TrialItems(ctx, texts)
	if err != nil {
		return err
	}
	var same marks.Same
	for id, m := range second {
		if x := first[id]; x.Names != nil && m.Names != nil {
			same.Add(*x.Names == *m.Names)
		}
	}
	type seer struct {
		name string
		sees func(id string) (named, read bool)
	}
	var seers []seer
	for _, r := range readers {
		if r.fields["entities"] {
			seers = append(seers, seer{r.name, func(id string) (bool, bool) {
				res, ok := r.readings[id]
				return len(res.Entities) > 0 || res.PrivatePersonMentions > 0, ok
			}})
		}
	}
	for _, l := range []struct {
		name  string
		every bool
	}{{"our list of names, the clear ones", false}, {"our list of names, all", true}} {
		seers = append(seers, seer{l.name, func(id string) (bool, bool) {
			it, ok := items[id]
			return ok && slices.ContainsFunc(reg.Find(it.Text), func(m entities.Match) bool { return l.every || !m.Ambiguous }), ok
		}})
	}
	// Nothing is lost where the only name is a private person's.
	private, by := map[string]bool{}, "nobody"
	if len(readers) > 0 {
		by = readers[0].name
		for id, res := range readers[0].readings {
			private[id] = len(res.Entities) == 0 && res.PrivatePersonMentions > 0
		}
	}
	o.printf("\nnames: the person sees one in %d comments and none in %d; the second time the same in %d of %d\n", with, without, same.Right, same.Of)
	o.printf("of those with a name, how many each calls nameless, of 100 and where that lies 19 times of 20 (at most 5 would do); in how many of these %s saw only a private person; of those without, in how many it sees one\n", by)
	t := table(o)
	t.printf("\tcalled nameless\tof 100\tonly a private person\tsees one where there is none\t\n")
	for _, s := range seers {
		var missed, wrong marks.Same
		only := 0
		for id, m := range first {
			named, read := s.sees(id)
			if !read || m.Names == nil {
				continue
			}
			if !*m.Names {
				wrong.Add(named)
				continue
			}
			missed.Add(!named)
			if !named && private[id] {
				only++
			}
		}
		t.printf("%s\t%d of %d\t%s\t%d\t%d of %d\t\n", s.name, missed.Right, missed.Of, missed, only, wrong.Right, wrong.Of)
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
