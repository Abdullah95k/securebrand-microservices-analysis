package pipeline_test

import (
	"context"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/fake"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/registry"
)

// loose answers with a topic of its own invention when the schema lists none.
type loose struct{ *fake.Provider }

func (l loose) Complete(ctx context.Context, req provider.Request) (*provider.Response, error) {
	r, err := l.Provider.Complete(ctx, req)
	b, _ := json.Marshal(req.Schema)
	if err == nil && !strings.Contains(string(b), "services.electricity") {
		r.Text = strings.ReplaceAll(r.Text, `"topics":["other"]`, `"topics":["services.moonlight","services"]`)
	}
	return r, err
}

// TestTopicIDsTrial: texts read before are read again in every way; the
// readings come back side by side, their cost is part of the day's spend, and
// no stored reading changes.
func TestTopicIDsTrial(t *testing.T) {
	e := setup(t, func(c *config.Analysis) {
		c.Pricing["fake"] = config.ModelPrice{Input: 1000, Output: 1000, CacheRead: 100}
		r := c.Routes[core.RouteComment]
		r.Model = "fake"
		c.Routes[core.RouteComment] = r
	})
	ctx := context.Background()
	e.ingest(t, post(), comment(1, "شبكة اسياسيل خايسة"), comment(2, "شكرا الكم"), comment(3, "شكرا الكم"), comment(4, "وين الفرع؟"))
	if err := e.p.SubmitBatches(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.p.PollBatches(ctx); err != nil {
		t.Fatal(err)
	}
	stored := func() int { return e.count(t, `SELECT count(*) FROM analysis.analyses`) }
	before := stored()
	reg, _ := registry.New(nil)
	reg.Add("primary", loose{e.primary}, true, 0)
	e.p.Providers = reg

	since := time.Now().Add(-48 * time.Hour)
	items, err := e.s.SampleTexts(ctx, core.RouteComment, since, 100, 20, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 5 {
		t.Fatalf("%d texts sampled, want the short post and the 4 comments", len(items))
	}
	if few, err := e.s.SampleTexts(ctx, core.RouteComment, since, 100, 2, 1); err != nil || len(few) != 2 {
		t.Fatalf("%d texts of one post, want 2 at most: %v", len(few), err)
	}
	ways := []pipeline.Way{{Form: prompt.Form{IDs: prompt.TopicIDsAll}}, {Form: prompt.Form{IDs: prompt.TopicIDsAll}},
		{Form: prompt.Form{IDs: prompt.TopicIDsTopics}}, {Form: prompt.Form{IDs: prompt.TopicIDsNone}}}
	trial := &pipeline.TopicIDsTrial{P: e.p, Ways: ways, MaxUSD: 1000}
	if est, err := trial.Estimate(ctx, core.RouteComment, items); err != nil || est <= 0 {
		t.Fatalf("estimate %v: %v", est, err)
	}
	texts, took, err := trial.Run(ctx, core.RouteComment, items)
	if err != nil {
		t.Fatal(err)
	}
	if len(texts) != 4 {
		t.Fatalf("%d texts, want 4: the same comment twice counts once", len(texts))
	}
	for _, x := range texts {
		for w, r := range x.Results {
			if r == nil {
				t.Fatalf("no reading %d", w)
			}
			if want := map[bool]string{false: "other", true: "services"}[w == 3]; strings.Join(r.Topics, " ") != want {
				t.Errorf("reading %d has the topics %v, want %s", w, r.Topics, want)
			}
		}
	}
	for w, way := range took {
		if way.Way != ways[w] || way.Requests != 2 || way.Failed != 0 || way.USD <= 0 {
			t.Errorf("way %d: %+v", w, way)
		}
		if want := map[bool]int{false: 0, true: 4}[w == 3]; way.Problems.InvalidTopics != want {
			t.Errorf("way %d: %d topics not on the list, want %d", w, way.Problems.InvalidTopics, want)
		}
	}
	if n := stored(); n != before {
		t.Errorf("%d readings stored, %d before", n, before)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.provider_requests WHERE route = $1 AND status = 'done' AND cost_usd > 0`, pipeline.RouteCompare); n != 8 {
		t.Errorf("%d requests in the day's spend, want 8", n)
	}
	for _, d := range pipeline.TrialDiffs(texts, 3) {
		want := 0.0
		if strings.HasPrefix(d.Field, "topics") || strings.HasSuffix(d.Field, "in common") {
			want = 1
		}
		if d.Texts != 4 || d.Noise != 0 || d.Way != want || d.Above() != (want > 0) {
			t.Errorf("%+v, want a difference of %v", d, want)
		}
	}
	// At its limit it stops, and says so.
	trial = &pipeline.TopicIDsTrial{P: e.p, Ways: ways, MaxUSD: 1e-9}
	if _, _, err := trial.Run(ctx, core.RouteComment, items); err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Errorf("past its limit: %v", err)
	}
}

// TestSchemaIDsSetting: every way of listing the IDs is a value of the
// setting, nothing else is, and the requests follow it.
func TestSchemaIDsSetting(t *testing.T) {
	for _, way := range append([]prompt.TopicIDs{"some", ""}, prompt.TopicIDsWays...) {
		full, err := config.Load("")
		if err != nil {
			t.Fatal(err)
		}
		full.Analysis.Topics.SchemaIDs = string(way)
		err = full.Analysis.Validate()
		if known := slices.Contains(prompt.TopicIDsWays, way); known != (err == nil) {
			t.Errorf("%q: %v", way, err)
		}
	}
	e := setup(t, func(c *config.Analysis) { c.Topics.SchemaIDs = string(prompt.TopicIDsNone) })
	var asked string
	e.primary.Refuse = func(r provider.Request) bool {
		b, _ := json.Marshal(r.Schema)
		asked = string(b)
		return false
	}
	ctx := context.Background()
	e.ingest(t, post(), comment(1, "وين الفرع؟"))
	if err := e.p.SubmitBatches(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.p.PollBatches(ctx); err != nil {
		t.Fatal(err)
	}
	if asked == "" || strings.Contains(asked, "services.electricity") {
		t.Errorf("the request's schema still lists the topics: %.200s", asked)
	}
}

// TestTrialDiffs: only what differs more than two equal readings do, beyond
// chance, counts as above the noise.
func TestTrialDiffs(t *testing.T) {
	r := func(mood string) *core.Result { return &core.Result{Sentiment: mood} }
	mood := func(texts []pipeline.TrialText) pipeline.FieldDiff {
		for _, d := range pipeline.TrialDiffs(texts, 2) {
			if d.Field == "mood" {
				return d
			}
		}
		t.Fatal("no mood")
		return pipeline.FieldDiff{}
	}
	var same, other []pipeline.TrialText
	for i := range 300 {
		three := []*core.Result{r("neutral"), r("neutral"), r("neutral")}
		if i%10 == 0 {
			three[i/10%3] = r("mixed") // each of the three errs as often as the others
		}
		a, b, c := three[0], three[1], three[2]
		same = append(same, pipeline.TrialText{Requests: []int{i / 10, i / 10, i / 10}, Results: []*core.Result{a, b, c}})
		if i%2 == 0 {
			c = r("negative")
		}
		other = append(other, pipeline.TrialText{Requests: []int{i / 10, i / 10, i / 10}, Results: []*core.Result{a, b, c}})
	}
	d := mood(same)
	if d.Texts != 300 || math.Abs(d.Noise-20.0/300) > 1e-9 || math.Abs(d.Way-d.Noise) > 1e-9 || d.Above() {
		t.Errorf("%+v, want 6.7%% twice, within the noise", d)
	}
	if d := mood(other); !d.Above() {
		t.Errorf("%+v, want it above the noise", d)
	}
	// Texts without an answer don't count, and one request can't tell chance.
	some := append([]pipeline.TrialText{{Requests: make([]int, 3), Results: []*core.Result{r("neutral"), nil, r("neutral")}}}, other[0])
	if d := mood(some); d.Texts != 1 || d.Above() {
		t.Errorf("%+v, want one text and no verdict", d)
	}
}

// TestTrialDiffsTopics: one topic more makes the lists differ; "in common"
// asks whether two readings share any.
func TestTrialDiffsTopics(t *testing.T) {
	r := func(topics ...string) *core.Result { return &core.Result{Topics: topics} }
	usual := r("services.water", "economy")
	for _, tc := range []struct {
		name                          string
		way                           *core.Result
		topics, none, areas, noneArea float64
	}{
		{"the same in another order", r("economy", "services.water"), 0, 0, 0, 0},
		{"one more", r("services.water", "economy", "politics"), 1, 0, 1, 0},
		{"others of the same areas", r("services.roads", "economy.jobs"), 1, 1, 0, 0},
		{"something else", r("politics"), 1, 1, 1, 1},
		{"none", r(), 1, 1, 1, 1},
	} {
		got := map[string]float64{}
		for _, d := range pipeline.TrialDiffs([]pipeline.TrialText{{Requests: make([]int, 3), Results: []*core.Result{usual, usual, tc.way}}}, 2) {
			got[d.Field] = d.Way
		}
		for field, want := range map[string]float64{"topics": tc.topics, "no topic in common": tc.none, "topics' areas": tc.areas, "no area in common": tc.noneArea} {
			if g, ok := got[field]; !ok || g != want {
				t.Errorf("%s, %s: %v, want %v", tc.name, field, g, want)
			}
		}
	}
	for _, d := range pipeline.TrialDiffs([]pipeline.TrialText{{Requests: make([]int, 3), Results: []*core.Result{r(), r(), r()}}}, 2) {
		if d.Way != 0 {
			t.Errorf("no topic in any: %s %v, want 0", d.Field, d.Way)
		}
	}
}
