package main

import (
	"context"
	"errors"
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

// muchText is from how many letters of its own on a post has much text; under
// pipeline.LittleText it has little.
const muchText = 201

// postTags are what a post is told apart by: how much it says itself, and what
// its pictures and videos show. One of each row fits.
var postTags = [][]struct{ tag, name string }{
	{
		{"little", fmt.Sprintf("under %d letters", pipeline.LittleText)},
		{"some", fmt.Sprintf("%d to %d letters", pipeline.LittleText, muchText-1)},
		{"much", fmt.Sprintf("over %d letters", muchText-1)},
	},
	{
		{"picture", "pictures"},
		{"speech", "a video with speech"},
		{"silent", "a video, no speech"},
		{"cover", "only a video's cover"},
		{"nothing", "nothing was read"},
	},
}

// tagsOf are a post's two postTags, by its text and by what a model was told of
// its pictures and videos.
func tagsOf(text string, shows []prompt.Shown) [2]string {
	out := [2]string{"some", "nothing"}
	switch n := textnorm.OwnLetters(text); {
	case n < pipeline.LittleText:
		out[0] = "little"
	case n >= muchText:
		out[0] = "much"
	}
	has := func(is func(prompt.Shown) bool) bool { return slices.ContainsFunc(shows, is) }
	switch {
	case has(func(s prompt.Shown) bool { return s.Speech != "" }):
		out[1] = "speech"
	case has(func(s prompt.Shown) bool { return s.Kind == prompt.ShownVideo }):
		out[1] = "silent"
	case has(func(s prompt.Shown) bool { return s.Kind == prompt.ShownImage }):
		out[1] = "picture"
	case len(shows) > 0:
		out[1] = "cover"
	}
	return out
}

// parseTags reads --only: postTags, comma-separated; a post with one of them
// counts. Empty: every text.
func parseTags(s string) ([]string, error) {
	if s == "" {
		return nil, nil
	}
	var known []string
	for _, row := range postTags {
		for _, t := range row {
			known = append(known, t.tag)
		}
	}
	tags := strings.Split(s, ",")
	for i, t := range tags {
		if tags[i] = strings.TrimSpace(t); !slices.Contains(known, tags[i]) {
			return nil, fmt.Errorf("--only knows %s, not %q", strings.Join(known, ", "), t)
		}
	}
	return tags, nil
}

// runText is a text of one of several runs. Place and Request are numbers
// among all of them: each run's places begin above the next thousand, so that a
// text erased at the end of one run moves no number of the next.
type runText struct {
	store.TrialText
	run   string
	place int // in its run
}

// trialRuns is what several runs read, put together.
type trialRuns struct {
	runs  []string
	texts [][]runText // of each run, in the order of their places
	last  int         // the last place
	by    []map[trialPass]map[string]core.Result
	seen  map[string]store.SeenPicture
	tags  map[string][2]string // filled by tag
}

func loadRuns(ctx context.Context, st *store.Store, runs []string) (*trialRuns, error) {
	t := &trialRuns{seen: map[string]store.SeenPicture{}}
	known := map[string]bool{}
	requests := 0
	for _, run := range runs {
		if run = strings.TrimSpace(run); run == "" || slices.Contains(t.runs, run) {
			return nil, errors.New("--run names each run once, comma-separated")
		}
		texts, err := st.TrialTexts(ctx, run)
		if err != nil {
			return nil, err
		}
		if len(texts) == 0 {
			return nil, fmt.Errorf("run %q has no texts", run)
		}
		readings, err := st.TrialReadings(ctx, run)
		if err != nil {
			return nil, err
		}
		slices.SortFunc(texts, func(a, b store.TrialText) int { return a.Place - b.Place })
		var of []runText
		seen := pipeline.SeenFirst(readings)
		place, request := (t.last+999)/1000*1000, requests
		for _, x := range texts {
			r := runText{TrialText: x, run: run, place: x.Place}
			r.Place, r.Request = place+x.Place, request+x.Request
			t.last, requests = max(t.last, r.Place), max(requests, r.Request)
			if known[x.ContentID] {
				continue // in two runs: the first's counts
			}
			known[x.ContentID] = true
			of = append(of, r)
			if s, ok := seen[x.ContentID]; ok {
				t.seen[x.ContentID] = s
			}
		}
		t.runs, t.texts, t.by = append(t.runs, run), append(t.texts, of), append(t.by, byWay(readings))
	}
	return t, nil
}

// tag says of every text still there what its post is told apart by.
func (t *trialRuns) tag(ctx context.Context, st *store.Store) error {
	var texts []store.TrialText
	for _, of := range t.texts {
		for _, x := range of {
			texts = append(texts, x.TrialText)
		}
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
	shows, err := postsShow(ctx, st, posts, t.seen, shownLetters)
	if err != nil {
		return err
	}
	t.tags = map[string][2]string{}
	for id, it := range items {
		t.tags[id] = tagsOf(pipeline.PostTextOf(it, posts), shows[postOf(it)])
	}
	return nil
}

// has reports whether a text's post has one of the tags.
func (t *trialRuns) has(id string, tags ...string) bool {
	of, ok := t.tags[id]
	return ok && (slices.Contains(tags, of[0]) || slices.Contains(tags, of[1]))
}

// writeWhere prints for which posts a way that asks about them as a whole
// changes the reading, over several runs: by what their pictures and videos show
// and by how much they say themselves. Counts only.
func writeWhere(ctx context.Context, o *ew, st *store.Store, runs []string) error {
	t, err := loadRuns(ctx, st, runs)
	if err != nil {
		return err
	}
	var ways []string
	for _, by := range t.by {
		for k := range by {
			if pipeline.WholeWay(k.way) && !slices.Contains(ways, k.way) {
				ways = append(ways, k.way)
			}
		}
	}
	if len(ways) == 0 {
		return errors.New("several runs are only put together for today+about and today+seen, and none of these has one")
	}
	if err := t.tag(ctx, st); err != nil {
		return err
	}
	slices.Sort(ways)
	for _, way := range ways {
		var all []whereText
		for i, of := range t.texts {
			by := t.by[i]
			for _, x := range of {
				first, a := by[trialPass{pipeline.TrialToday, 1}][x.ContentID]
				again, b := by[trialPass{pipeline.TrialToday, 2}][x.ContentID]
				other, c := by[trialPass{way, 1}][x.ContentID]
				if _, there := t.tags[x.ContentID]; !there || !a || !b || !c || x.Route != core.RoutePost {
					continue
				}
				again = pipeline.WholePost(first, again) // the names are the first's in all three
				all = append(all, whereText{x, pipeline.Reread{Request: x.Request, First: &first, Again: &again, Other: &other}})
			}
		}
		t.writeWay(o, way, all)
	}
	return o.err
}

type whereText struct {
	runText
	read pipeline.Reread
}

func (t *trialRuns) writeWay(o *ew, way string, all []whereText) {
	o.printf("\n%s: for which posts the reading changes (run %s)\n"+
		"Of 100 posts: how many change between two readings as today → between the new one and those two, and how many more that is ± its margin.\n"+
		"The names are the same in all three. The groups are as large as they were drawn, not as they come in production.\n", way, strings.Join(t.runs, " and "))
	w := table(o)
	w.printf("\tposts\twhat a client sees first\tmore\tmood\tmore\ttopics, none in common\tmore\tno topic, or only \"other\"\t\n")
	row := func(name string, of func(whereText) bool) {
		var texts []pipeline.Reread
		var pairs []pipeline.TrialPair
		for _, x := range all {
			if of(x) {
				texts = append(texts, x.read)
				pairs = append(pairs, pipeline.TrialPair{Today: x.read.First, Other: x.read.Other})
			}
		}
		if len(texts) == 0 {
			return
		}
		w.printf("%s\t%d\t", name, len(texts))
		for _, field := range []string{pipeline.FieldAll, pipeline.FieldMood, pipeline.FieldTopicInCommon} {
			d := pipeline.Moves(texts, field)
			more := fmt.Sprintf("%+.0f", 100*(d.Way-d.Noise))
			if !math.IsInf(d.Margin, 0) {
				more += fmt.Sprintf(" ± %.0f", 100*d.Margin)
			}
			w.printf("%.0f → %.0f\t%s\t", 100*d.Noise, 100*d.Way, more)
		}
		a, b := pipeline.SaysNothing(pairs)
		w.printf("%.0f → %.0f\t\n", 100*float64(a)/float64(len(pairs)), 100*float64(b)/float64(len(pairs)))
	}
	row("all", func(whereText) bool { return true })
	if len(t.runs) > 1 {
		for _, run := range t.runs {
			row("  of run "+run, func(x whereText) bool { return x.run == run })
		}
	}
	rule := func(x whereText) bool { return t.has(x.ContentID, "little", "speech") }
	row("little text, or a video with speech", rule)
	row("neither", func(x whereText) bool { return !rule(x) })
	for _, length := range postTags[0] {
		row(length.name, func(x whereText) bool { return t.has(x.ContentID, length.tag) })
	}
	for _, kind := range postTags[1] {
		row(kind.name, func(x whereText) bool { return t.has(x.ContentID, kind.tag) })
		for _, length := range postTags[0] {
			row("  "+length.name, func(x whereText) bool { return t.has(x.ContentID, kind.tag) && t.has(x.ContentID, length.tag) })
		}
	}
	w.end()
}
