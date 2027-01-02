package main

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/eval"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// pageShown is how many letters of a post's pictures and videos a page for a
// person shows: more than a model is told, for the person judges it.
const pageShown = 1500

// shownLetters is how many a model is told by default
// (analysis.media_context.max_chars).
const shownLetters = 900

// postOf is the post a text belongs to.
func postOf(it core.Item) string {
	if it.Kind == core.KindPost || it.ThreadID == "" {
		return it.ContentID
	}
	return it.ThreadID
}

// postsShow is what the posts' pictures and videos show, by post. posts are
// the items around the texts, by content ID; seen is what a run read in their
// pictures itself, in place of what is stored.
func postsShow(ctx context.Context, st *store.Store, posts map[string]core.Item, seen map[string]store.SeenPicture, limit int) (map[string][]prompt.Shown, error) {
	var need []string
	for id, it := range posts {
		if it.Kind == core.KindPost {
			need = append(need, id)
		}
	}
	files, err := st.PostsMedia(ctx, need)
	if err != nil {
		return nil, err
	}
	for id, s := range seen {
		files[id] = []store.PostMedia{s.PostMedia()}
	}
	out := map[string][]prompt.Shown{}
	for id, f := range files {
		post := posts[id]
		out[id] = pipeline.Shown(&post, f, limit)
	}
	return out, nil
}

// changedFields are what the pictures and videos may change, as shares of the
// texts whose reading differs.
var changedFields = []struct{ field, name string }{
	{pipeline.FieldAll, "what a client sees first"},
	{pipeline.FieldMood, "mood"},
	{pipeline.FieldNotOpposite, "mood, to the opposite"},
	{pipeline.FieldTopicInCommon, "topics, none in common"},
	{pipeline.FieldTopicsSame, "topics, any"},
	{pipeline.FieldNamesSame, "names on our list, any"},
	{pipeline.FieldToward, "mood toward a name both found"},
	{pipeline.FieldIntent, "intent"},
	{pipeline.FieldSignals, "signals and advertising, any"},
}

// namesFields are those of changedFields that speak of names: nothing to compare
// where the names are the first reading's (pipeline.WholeWay).
var namesFields = []string{pipeline.FieldNamesSame, pipeline.FieldToward}

// besideMedia are the texts of one group, read again without and read with what
// their posts show, each beside the first reading.
type besideMedia struct {
	again, media []pipeline.TrialPair
	// repeated is again as it was answered, where again itself has the first
	// reading's names (pipeline.WholeWay).
	repeated []core.Result
	names    []pipeline.NameReadings
	places   pipeline.NamePlaces
}

// groupTable prints a table with a column for each group of texts.
type groupTable struct {
	*reportTable
	groups []string
	of     map[string]*besideMedia
}

func (t groupTable) head() { t.printf("\t%s\t\n", strings.Join(t.groups, "\t")) }

func (t groupTable) line(name string, cell func(*besideMedia) string) {
	t.printf("%s\t", name)
	for _, g := range t.groups {
		t.printf("%s\t", cell(t.of[g]))
	}
	t.printf("\n")
}

// writeMediaReport prints what changes when a model is told what the post's
// pictures and videos show, beside what changes when it reads the same once
// more. Counts only.
func writeMediaReport(ctx context.Context, o *ew, st *store.Store, texts []store.TrialText, readings []store.TrialReading, by map[trialPass]map[string]core.Result, order []trialPass) error {
	if !slices.ContainsFunc(order, func(k trialPass) bool { _, ok := pipeline.MediaWay(k.way); return ok && len(by[k]) > 0 }) {
		return o.err
	}
	items, err := st.TrialItems(ctx, texts)
	if err != nil {
		return err
	}
	var need []string
	for _, it := range items {
		need = append(need, postOf(it))
	}
	slices.Sort(need)
	posts, err := st.ItemsByID(ctx, slices.Compact(need))
	if err != nil {
		return err
	}
	shows, err := postsShow(ctx, st, posts, pipeline.SeenFirst(readings), shownLetters)
	if err != nil {
		return err
	}
	reg, err := st.LoadRegistry(ctx)
	if err != nil {
		return err
	}
	followed, err := st.LoadNames(ctx)
	if err != nil {
		return err
	}
	letters, spoken := 0, 0
	for _, s := range shows {
		letters += prompt.Letters(s)
		if slices.ContainsFunc(s, func(x prompt.Shown) bool { return x.Speech != "" }) {
			spoken++
		}
	}
	o.printf("\n%d posts of these texts show something that was read, %d of them with speech; on average %d letters go along, at most %d.\n",
		len(shows), spoken, letters/max(1, len(shows)), shownLetters)
	for i, k := range order {
		base, ok := pipeline.MediaWay(k.way)
		first, again := by[trialPass{base, 1}], by[trialPass{base, 2}]
		if !ok || len(by[k]) == 0 || len(first) == 0 {
			continue
		}
		whole := pipeline.WholeWay(k.way)
		var groups []string
		pairs := map[string]*besideMedia{}
		add := func(group string, x store.TrialText) {
			a, ok := first[x.ContentID]
			b, too := by[k][x.ContentID]
			if !ok || !too {
				return
			}
			if pairs[group] == nil {
				pairs[group] = &besideMedia{}
				groups = append(groups, group)
			}
			p := pairs[group]
			p.media = append(p.media, pipeline.TrialPair{Request: x.Request, Today: &a, Other: &b})
			if c, ok := again[x.ContentID]; ok {
				if whole {
					p.repeated = append(p.repeated, c)
					c = pipeline.WholePost(a, c)
				}
				p.again = append(p.again, pipeline.TrialPair{Request: x.Request, Today: &a, Other: &c})
				p.names = append(p.names, pipeline.NameReadings{Request: x.Request, First: &a, Again: &c, Media: &b,
					Text: items[x.ContentID].Text, Shown: prompt.ShownText(shows[postOf(items[x.ContentID])])})
			}
		}
		for _, x := range texts {
			it, ok := items[x.ContentID]
			if !ok {
				continue
			}
			kind := routeName(x.Route)
			add(kind, x)
			if textnorm.OwnLetters(pipeline.PostTextOf(it, posts)) < pipeline.LittleText {
				add(kind+", little text", x)
			} else {
				add(kind+", more text", x)
			}
			add(kind+", "+platformName(x.ContentID), x)
		}
		slices.Sort(groups)
		o.printf("\n%s: how many of 100 readings change, beside those that change when nothing is new\n"+
			"(the same request once more → with what the post shows). Little text: the post has under %d letters of its own.\n", mark(i), pipeline.LittleText)
		if whole {
			o.printf("The names and the mood toward them are the first reading's on both sides: %s was asked only about the post as a whole.\n", mark(i))
		}
		t := groupTable{table(o), groups, pairs}
		t.head()
		t.line("texts", func(p *besideMedia) string { return fmt.Sprint(len(p.media)) })
		for _, f := range changedFields {
			if whole && slices.Contains(namesFields, f.field) {
				continue
			}
			changed := func(ps []pipeline.TrialPair) string {
				for _, a := range pipeline.Agreements(ps) {
					if a.Field == f.field && a.Texts > 0 {
						return fmt.Sprintf("%.0f", 100*(1-a.Same))
					}
				}
				return "-"
			}
			t.line(f.name, func(p *besideMedia) string { return changed(p.again) + " → " + changed(p.media) })
		}
		t.end()
		o.printf("\nand what the readings hold, without → with what the post shows\n")
		t = groupTable{table(o), groups, pairs}
		t.head()
		t.line("no topic, or only \"other\", of 100", func(p *besideMedia) string {
			a, b := pipeline.SaysNothing(p.media)
			return fmt.Sprintf("%.0f → %.0f", 100*float64(a)/float64(len(p.media)), 100*float64(b)/float64(len(p.media)))
		})
		neutral := func(p *besideMedia) string {
			for _, f := range pipeline.Moods(p.media) {
				if f.Name == core.SentimentNeutral {
					return fmt.Sprintf("%.0f → %.0f", 100*float64(f.Today)/float64(len(p.media)), 100*float64(f.Both+f.Only)/float64(len(p.media)))
				}
			}
			return "-"
		}
		t.line("neutral, of 100", neutral)
		for at, f := range pipeline.Given(nil) {
			if f.Name == "topics' areas" || whole && f.Name != "topics" {
				continue
			}
			t.line(f.Name+" a text", func(p *besideMedia) string {
				x, n := pipeline.Given(p.media)[at], float64(len(p.media))
				return fmt.Sprintf("%.2f → %.2f", float64(x.Today)/n, float64(x.Both+x.Only)/n)
			})
		}
		t.end()

		if whole {
			writeWholePosts(o, groups, pairs)
			continue
		}
		for _, p := range pairs {
			p.places = pipeline.PlacesOfNames(reg, followed, p.names)
		}
		writeNamePlaces(o, groups, pairs, pipeline.NamedWay(k.way))
	}
	writeSeenPictures(o, readings)
	return o.err
}

// writeNamePlaces prints where the names of our list stand that the readings
// give, and which of them a reading with what the posts show leaves out. named:
// it was asked about each of them.
func writeNamePlaces(o *ew, groups []string, pairs map[string]*besideMedia, named bool) {
	o.printf("\nnames on our list: where they stand, by the readings with the same request twice (first / again) and with what the post shows.\n" +
		"Only a change well above the one from first to again isn't chance.\n")
	t := groupTable{table(o), groups, pairs}
	t.head()
	per := func(n, all int) float64 { return 100 * float64(n) / float64(max(1, all)) }
	t.line("a text: first / again → shown", func(p *besideMedia) string {
		n, all := p.places, float64(max(1, p.places.Texts))
		return fmt.Sprintf("%.2f / %.2f → %.2f", float64(n.First)/all, float64(n.Again)/all, float64(n.Media)/all)
	})
	t.line(fmt.Sprintf("readings with %d names, the most kept: first / again → shown", prompt.MaxEntities), func(p *besideMedia) string {
		return fmt.Sprintf("%d / %d → %d", p.places.FirstFull, p.places.AgainFull, p.places.MediaFull)
	})
	t.line("names that stand clearly in the text", func(p *besideMedia) string { return fmt.Sprint(p.places.Clear) })
	t.line("  of 100 of them given: first / again → shown", func(p *besideMedia) string {
		n := p.places
		return fmt.Sprintf("%.0f / %.0f → %.0f", per(n.FirstClear, n.Clear), per(n.AgainClear, n.Clear), per(n.MediaClear, n.Clear))
	})
	t.line("  the change and its margin", func(p *besideMedia) string {
		if n := p.places; n.Clear > 0 && !math.IsInf(n.Margin, 0) {
			return fmt.Sprintf("%+.1f ± %.1f", 100*n.Change, 100*n.Margin)
		}
		return "-"
	})
	if named {
		t.line("  not given: answered that the post isn't about it / no answer", func(p *besideMedia) string { return fmt.Sprintf("%d / %d", p.places.No, p.places.Silent) })
		t.line("  given by both without the pictures", func(p *besideMedia) string { return fmt.Sprint(p.places.Sure) })
		t.line("    of 100 of these: isn't about it / no answer", func(p *besideMedia) string {
			n := p.places
			return fmt.Sprintf("%.1f / %.1f", per(n.SureNo, n.Sure), per(n.SureGone, n.Sure))
		})
	}
	t.line("  followed by a client, and of 100 of these", func(p *besideMedia) string {
		n := p.places
		return fmt.Sprintf("%d: %.0f / %.0f → %.0f", n.Followed, per(n.FirstFollowed, n.Followed), per(n.AgainFollowed, n.Followed), per(n.MediaFollowed, n.Followed))
	})
	beside := func(name string, of func(pipeline.NamePlaces) (again, media pipeline.NamesBeside)) {
		for _, r := range []struct {
			name string
			of   func(pipeline.NamesBeside) int
		}{
			{name, func(b pipeline.NamesBeside) int { return b.All }},
			{"  in the text itself", func(b pipeline.NamesBeside) int { return b.Own }},
			{"  only in what is shown or said", func(b pipeline.NamesBeside) int { return b.Shown }},
			{"  in neither", func(b pipeline.NamesBeside) int { return b.All - b.Own - b.Shown }},
		} {
			t.line(r.name, func(p *besideMedia) string {
				again, media := of(p.places)
				return fmt.Sprintf("%d → %d", r.of(again), r.of(media))
			})
		}
	}
	beside("names only the first has: beside again → shown", func(n pipeline.NamePlaces) (a, b pipeline.NamesBeside) { return n.AgainLost, n.MediaLost })
	beside("names the first hasn't: again → shown", func(n pipeline.NamePlaces) (a, b pipeline.NamesBeside) { return n.AgainNew, n.MediaNew })
	t.end()
}

// writeWholePosts prints how often a post's mood contradicts the names of its
// own reading: in one reading alone, and where the mood comes from another one.
func writeWholePosts(o *ew, groups []string, pairs map[string]*besideMedia) {
	o.printf("\na post's mood beside the mood toward its names, of 100 posts: in one reading alone (first / again), then with\n" +
		"the first reading's names and the mood of again → of what the post shows\n")
	t := groupTable{table(o), groups, pairs}
	t.head()
	t.line("posts with a name", func(p *besideMedia) string {
		n := 0
		for _, x := range p.media {
			if len(x.Today.Entities) > 0 {
				n++
			}
		}
		return fmt.Sprint(n)
	})
	for _, r := range []struct {
		name string
		of   func(*core.Result) bool
	}{
		{"the opposite of the mood toward all its names", func(r *core.Result) bool { all, _ := pipeline.AgainstNames(r); return all }},
		{"the opposite toward one at least, and toward none the same", func(r *core.Result) bool { _, some := pipeline.AgainstNames(r); return some }},
	} {
		t.line(r.name, func(p *besideMedia) string {
			share := func(n, of int) string { return fmt.Sprintf("%.1f", 100*float64(n)/float64(max(1, of))) }
			first, repeated, again, shown := 0, 0, 0, 0
			for _, x := range p.media {
				first, shown = first+one(r.of(x.Today)), shown+one(r.of(x.Other))
			}
			for i, x := range p.again {
				repeated, again = repeated+one(r.of(&p.repeated[i])), again+one(r.of(x.Other))
			}
			return share(first, len(p.media)) + " / " + share(repeated, len(p.again)) + ", " + share(again, len(p.again)) + " → " + share(shown, len(p.media))
		})
	}
	t.end()
}

func one(yes bool) int {
	if yes {
		return 1
	}
	return 0
}

// writeSeenPictures prints how far the same picture is read the same once more,
// and how far when the request also asks about its whole post.
func writeSeenPictures(o *ew, readings []store.TrialReading) {
	first := pipeline.SeenFirst(readings)
	beside := func(way string, pass int) eval.ImageAgreement {
		var pairs []eval.ImagePair
		for _, r := range readings {
			if a, ok := first[r.ContentID]; ok && r.Way == way && r.Pass == pass && r.Seen != nil {
				pairs = append(pairs, eval.ImagePair{Outcome: store.TrialOK, Reference: &a.Result, Other: &r.Seen.Result})
			}
		}
		return eval.CompareImages(pairs)
	}
	again, with := beside(pipeline.TrialPictures, 2), beside(pipeline.TrialToday+pipeline.TrialSeen, 1)
	if again.Answered == 0 || with.Answered == 0 {
		return
	}
	o.printf("\nthe pictures themselves, beside their first reading: the same request once more, and with the whole post asked about in it, too\n")
	t := table(o)
	t.printf("\tonce more\twith the whole post\t\n")
	line := func(name string, cell func(eval.ImageAgreement) string) {
		t.printf("%s\t%s\t%s\t\n", name, cell(again), cell(with))
	}
	line("pictures", func(a eval.ImageAgreement) string { return fmt.Sprint(a.Answered) })
	line("the same mood, of 100", func(a eval.ImageAgreement) string {
		return fmt.Sprintf("%.1f ± %.1f", 100*a.Sentiment, 196*math.Sqrt(a.Sentiment*(1-a.Sentiment)/float64(a.Answered)))
	})
	for _, f := range []struct {
		name string
		of   func(eval.ImageAgreement) eval.PRF
	}{
		{"words of the writing", func(a eval.ImageAgreement) eval.PRF { return a.Words }},
		{"topics", func(a eval.ImageAgreement) eval.PRF { return a.Topics }},
		{"logos", func(a eval.ImageAgreement) eval.PRF { return a.Logos }},
		{"names", func(a eval.ImageAgreement) eval.PRF { return a.Entities }},
	} {
		line(f.name+": found again, and how many more", func(a eval.ImageAgreement) string {
			x := f.of(a)
			if x.TP+x.FN == 0 {
				return fmt.Sprintf("0: -, +%d", x.FP)
			}
			return fmt.Sprintf("%d: %.1f%%, +%d", x.TP+x.FN, 100*x.R, x.FP)
		})
	}
	t.end()
}
