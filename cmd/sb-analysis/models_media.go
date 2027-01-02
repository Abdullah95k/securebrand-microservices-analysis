package main

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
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
// the items around the texts, by content ID.
func postsShow(ctx context.Context, st *store.Store, posts map[string]core.Item, limit int) (map[string][]prompt.Shown, error) {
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

// writeMediaReport prints what changes when a model is told what the post's
// pictures and videos show, beside what changes when it reads the same once
// more. Counts only.
func writeMediaReport(ctx context.Context, o *ew, st *store.Store, texts []store.TrialText, by map[trialPass]map[string]core.Result, order []trialPass) error {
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
	shows, err := postsShow(ctx, st, posts, shownLetters)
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
		type both struct {
			again, media []pipeline.TrialPair
			names        []pipeline.NameReadings
			places       pipeline.NamePlaces
		}
		var groups []string
		pairs := map[string]*both{}
		add := func(group string, x store.TrialText) {
			a, ok := first[x.ContentID]
			b, too := by[k][x.ContentID]
			if !ok || !too {
				return
			}
			if pairs[group] == nil {
				pairs[group] = &both{}
				groups = append(groups, group)
			}
			p := pairs[group]
			p.media = append(p.media, pipeline.TrialPair{Request: x.Request, Today: &a, Other: &b})
			if c, ok := again[x.ContentID]; ok {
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
		t := table(o)
		row := func(name string, cell func(*both) string) {
			t.printf("%s\t", name)
			for _, g := range groups {
				t.printf("%s\t", cell(pairs[g]))
			}
			t.printf("\n")
		}
		t.printf("\t%s\t\n", strings.Join(groups, "\t"))
		row("texts", func(p *both) string { return fmt.Sprint(len(p.media)) })
		for _, f := range changedFields {
			changed := func(ps []pipeline.TrialPair) string {
				for _, a := range pipeline.Agreements(ps) {
					if a.Field == f.field && a.Texts > 0 {
						return fmt.Sprintf("%.0f", 100*(1-a.Same))
					}
				}
				return "-"
			}
			row(f.name, func(p *both) string { return changed(p.again) + " → " + changed(p.media) })
		}
		t.end()
		o.printf("\nand what the readings hold, without → with what the post shows\n")
		t = table(o)
		t.printf("\t%s\t\n", strings.Join(groups, "\t"))
		row("no topic, or only \"other\", of 100", func(p *both) string {
			a, b := pipeline.SaysNothing(p.media)
			return fmt.Sprintf("%.0f → %.0f", 100*float64(a)/float64(len(p.media)), 100*float64(b)/float64(len(p.media)))
		})
		neutral := func(p *both) string {
			for _, f := range pipeline.Moods(p.media) {
				if f.Name == core.SentimentNeutral {
					return fmt.Sprintf("%.0f → %.0f", 100*float64(f.Today)/float64(len(p.media)), 100*float64(f.Both+f.Only)/float64(len(p.media)))
				}
			}
			return "-"
		}
		row("neutral, of 100", neutral)
		for at, f := range pipeline.Given(nil) {
			if f.Name == "topics' areas" {
				continue
			}
			row(f.Name+" a text", func(p *both) string {
				x, n := pipeline.Given(p.media)[at], float64(len(p.media))
				return fmt.Sprintf("%.2f → %.2f", float64(x.Today)/n, float64(x.Both+x.Only)/n)
			})
		}
		t.end()

		for _, p := range pairs {
			p.places = pipeline.PlacesOfNames(reg, followed, p.names)
		}
		o.printf("\nnames on our list: where they stand, by the readings with the same request twice (first / again) and with what the post shows.\n" +
			"Only a change well above the one from first to again isn't chance.\n")
		t = table(o)
		t.printf("\t%s\t\n", strings.Join(groups, "\t"))
		per := func(n, all int) float64 { return 100 * float64(n) / float64(max(1, all)) }
		row("a text: first / again → shown", func(p *both) string {
			n, all := p.places, float64(max(1, p.places.Texts))
			return fmt.Sprintf("%.2f / %.2f → %.2f", float64(n.First)/all, float64(n.Again)/all, float64(n.Media)/all)
		})
		row(fmt.Sprintf("readings with %d names, the most kept: first / again → shown", prompt.MaxEntities), func(p *both) string {
			return fmt.Sprintf("%d / %d → %d", p.places.FirstFull, p.places.AgainFull, p.places.MediaFull)
		})
		row("names that stand clearly in the text", func(p *both) string { return fmt.Sprint(p.places.Clear) })
		row("  of 100 of them given: first / again → shown", func(p *both) string {
			n := p.places
			return fmt.Sprintf("%.0f / %.0f → %.0f", per(n.FirstClear, n.Clear), per(n.AgainClear, n.Clear), per(n.MediaClear, n.Clear))
		})
		row("  the change and its margin", func(p *both) string {
			if n := p.places; n.Clear > 0 && !math.IsInf(n.Margin, 0) {
				return fmt.Sprintf("%+.1f ± %.1f", 100*n.Change, 100*n.Margin)
			}
			return "-"
		})
		if pipeline.NamedWay(k.way) { // it was asked about each of them
			row("  not given: answered that the post isn't about it / no answer", func(p *both) string { return fmt.Sprintf("%d / %d", p.places.No, p.places.Silent) })
			row("  given by both without the pictures", func(p *both) string { return fmt.Sprint(p.places.Sure) })
			row("    of 100 of these: isn't about it / no answer", func(p *both) string {
				n := p.places
				return fmt.Sprintf("%.1f / %.1f", per(n.SureNo, n.Sure), per(n.SureGone, n.Sure))
			})
		}
		row("  followed by a client, and of 100 of these", func(p *both) string {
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
				row(r.name, func(p *both) string {
					again, media := of(p.places)
					return fmt.Sprintf("%d → %d", r.of(again), r.of(media))
				})
			}
		}
		beside("names only the first has: beside again → shown", func(n pipeline.NamePlaces) (a, b pipeline.NamesBeside) { return n.AgainLost, n.MediaLost })
		beside("names the first hasn't: again → shown", func(n pipeline.NamePlaces) (a, b pipeline.NamesBeside) { return n.AgainNew, n.MediaNew })
		t.end()
	}
	return o.err
}
