package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"slices"
	"text/tabwriter"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	plog "github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/log"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
)

// pastTopicsCmd brings back what was decided about topics before this
// database began, from the platform's ClickHouse, or counts it.
func pastTopicsCmd(args []string) error {
	fs := flag.NewFlagSet("past-readings topics", flag.ExitOnError)
	from := fs.String("from", "2026-11-01", "the decisions made from this day on (UTC)")
	until := fs.String("until", "2026-12-20", "until this day, not included; before 2026-12-23, when this database began")
	apply := fs.Bool("apply", false, "bring them back; without it they are only counted")
	least := fs.Int("min-readings", 20, "an approved topic that fewer readings carry comes back as a candidate, not on the list")
	daily := fs.Float64("daily-usd", 18, "show what the longer list costs of this amount a day")
	cfg := config.MustLoadFromFlags(fs, args)
	plog.Setup("sb-analysis", cfg.Log.Level, cfg.Log.Format)
	if !cfg.Analysis.Topics.Dynamic {
		return errors.New("analysis.topics.dynamic is off: the taxonomy file is the topic list")
	}
	run := &archiveRun{from: *from, until: *until, sample: 1, rows: 1}
	w, err := run.window()
	if err != nil {
		return errors.New("past-readings topics needs --from and --until as 2026-11-01 and 2026-12-20")
	}
	ctx := context.Background()
	db, err := run.open(ctx)
	if err != nil {
		return err
	}
	then, err := db.Topics(ctx, w)
	_ = db.Close()
	if err != nil {
		return err
	}
	st, done, err := storeOf(cfg)
	if err != nil {
		return err
	}
	defer done()
	return (&pastTopics{store: st, cfg: cfg.Analysis, then: then, least: *least, daily: *daily, apply: *apply}).run(ctx, os.Stdout)
}

type pastTopics struct {
	store *store.Store
	cfg   config.Analysis
	then  []taxonomy.Decided
	least int
	daily float64
	apply bool
}

func (c *pastTopics) run(ctx context.Context, w io.Writer) error {
	uses, err := c.store.TopicUses(ctx)
	if err != nil {
		return err
	}
	texts, err := c.store.TopicsReadTwice(ctx)
	if err != nil {
		return err
	}
	plan, err := c.store.PlanTopics(ctx, c.then, uses)
	if err != nil {
		return err
	}
	o := &ew{w: w}
	c.printPlan(o, plan)
	c.printTexts(o, plan, texts)
	c.printGrowth(o, plan, uses)
	if err := c.printCost(ctx, o, plan); err != nil {
		return err
	}
	if o.err != nil || !c.apply {
		o.printf("nothing changed: --apply brings them back\n")
		return o.err
	}
	_, version, err := c.store.RestoreTopics(ctx, c.then, uses, c.least, c.cfg.Topics.ApproveMinItems)
	if err != nil {
		return err
	}
	if version == "" {
		o.printf("nothing to bring back\n")
		return o.err
	}
	tax, err := c.store.LoadTaxonomy(ctx)
	if err != nil {
		return err
	}
	o.printf("done: the list is version %s, with %d topics\n", version, tax.Len())
	return o.err
}

func (c *pastTopics) held(p *taxonomy.PastPlan, least int) map[string]bool {
	return p.Held(least, c.cfg.Topics.ApproveMinItems)
}

func (c *pastTopics) printPlan(o *ew, p *taxonomy.PastPlan) {
	type sum struct{ topics, uses int }
	sums := map[string]map[taxonomy.PastWhy]*sum{taxonomy.Active: {}, taxonomy.Merged: {}, taxonomy.Rejected: {}}
	all := map[string]*sum{taxonomy.Active: {}, taxonomy.Merged: {}, taxonomy.Rejected: {}}
	for _, t := range p.Past {
		s := sums[t.Status][t.Why]
		if s == nil {
			s = &sum{}
			sums[t.Status][t.Why] = s
		}
		s.topics, s.uses = s.topics+1, s.uses+t.Uses
		all[t.Status].topics, all[t.Status].uses = all[t.Status].topics+1, all[t.Status].uses+t.Uses
	}
	listed, waiting := 0, 0
	for _, d := range p.Now {
		switch d.Status {
		case taxonomy.Active:
			listed++
		case taxonomy.Candidate:
			waiting++
		}
	}
	o.printf("topics decided then, and the readings that carry them, then and since (today: %d on the list, %d only proposed)\n", listed, waiting)
	for _, g := range []struct{ status, says string }{{taxonomy.Active, "approved"}, {taxonomy.Merged, "merged into another"}, {taxonomy.Rejected, "rejected"}} {
		o.printf("%s: %d, carried %d times\n", g.says, all[g.status].topics, all[g.status].uses)
		for _, f := range []struct {
			why  taxonomy.PastWhy
			says string
		}{
			{taxonomy.PastSame, "the same today: nothing to do"},
			{taxonomy.PastBack, "comes back"},
			{taxonomy.PastKeeps, "comes back, and today's topic of its name becomes a former ID"},
			{taxonomy.PastFormer, "becomes a former ID of today's topic of its name, which is the file's or a person decided on"},
			{taxonomy.PastUnder, "becomes a former ID of today's topic of its name, which has sub-topics"},
			{taxonomy.PastSince, "decided otherwise since: that stays"},
			{taxonomy.PastApart, "left apart: no place on today's list"},
		} {
			if s := sums[g.status][f.why]; s != nil {
				if f.why == taxonomy.PastBack && g.status != taxonomy.Active {
					f.says = "the decision comes back"
				}
				o.printf("  %6d topics, %9d times: %s\n", s.topics, s.uses, f.says)
			}
		}
	}
	follow := 0
	for _, t := range p.Today {
		if t.To != "" {
			follow++
		}
	}
	o.printf("today's topics that follow one of them by their name: %d\n", follow)
}

func (c *pastTopics) printTexts(o *ew, p *taxonomy.PastPlan, texts []taxonomy.TwiceRead) {
	posts, comments, words := p.Compare(texts)
	for _, k := range []struct {
		says string
		n    taxonomy.PastStands
	}{{"posts", posts}, {"comments", comments}} {
		o.printf("%s read twice: %d, of them with an approved topic then: %d. Today there:\n", k.says, k.n.Texts, k.n.Approved)
		o.printf("  %6d the same topic, %d another one approved since, %d one only proposed\n", k.n.Same, k.n.Listed, k.n.Proposed)
		o.printf("  %6d only a broad one of the same area, %d a broad one of another area, %d none\n", k.n.Area, k.n.Other, k.n.None)
		o.printf("  of the %d of another area: %d a topic that stood there then too, %d only its area did, %d neither\n", k.n.Other, k.n.OtherStood, k.n.OtherArea, k.n.OtherNew)
		o.printf("  to compare, %d with topics then but no approved one. Today there: %d one of the same, %d only the same area, %d another area, %d none\n",
			k.n.Plain, k.n.PlainSame, k.n.PlainArea, k.n.PlainNew, k.n.PlainNone)
	}
	o.printf("the %d approved since: %d have an ID approved then, %d a name\n", words.All, words.SameID, words.SameName)
	o.printf("  %6d stand mostly where one topic of then stood: perhaps the same in other words, or a part of it\n", words.SameTexts)
	o.printf("  %6d don't: new; %d in fewer than 3 texts read twice: can't be said\n", words.New, words.Few)
}

// printGrowth prints how many of today's proposals, and of the topics
// approved since, reach some limits: how analysis.topics.approve_min_items
// lets the list grow. One approved since is on the list, so most of its texts
// came after that: how often it was proposed before isn't in it.
func (c *pastTopics) printGrowth(o *ew, p *taxonomy.PastPlan, uses map[string]int) {
	o.printf("new topics of this database, by the texts that proposed them or carry them now (approve_min_items is %d)\n", c.cfg.Topics.ApproveMinItems)
	tw := tabwriter.NewWriter(o.w, 0, 4, 2, ' ', tabwriter.AlignRight)
	t := &ew{w: tw, err: o.err}
	t.printf("texts at least\tonly proposed\tapproved since, with the texts after it joined\t\n")
	for _, least := range []int{1, 5, 10, 25, 50, 100, 200} {
		proposed, approved := 0, 0
		for _, d := range p.Now {
			switch {
			case d.Status == taxonomy.Candidate && d.Seen >= least:
				proposed++
			case d.Status == taxonomy.Active && !d.File && uses[d.ID] >= least:
				approved++
			}
		}
		t.printf("%d\t%d\t%d\t\n", least, proposed, approved)
	}
	if o.err = t.err; o.err == nil {
		o.err = tw.Flush()
	}
}

// printCost prints what a longer list adds to every request that carries it,
// by how many readings a topic needs to be on it.
func (c *pastTopics) printCost(ctx context.Context, o *ew, p *taxonomy.PastPlan) error {
	stats, _, err := c.store.RequestCounts(ctx, time.Now().Add(-24*time.Hour))
	if err != nil {
		return err
	}
	var today []taxonomy.Decided
	for _, d := range p.Now {
		if d.Status == taxonomy.Active {
			today = append(today, d)
		}
	}
	now, err := c.sizes(today)
	if err != nil {
		return err
	}
	levels := []int{1, 5, 10, 20, 50, 100, 200, 500, 1000, 2000}
	if !slices.Contains(levels, c.least) {
		levels = append(levels, c.least)
		slices.Sort(levels)
	}
	tw := tabwriter.NewWriter(o.w, 0, 4, 2, ' ', tabwriter.AlignRight)
	t := &ew{w: tw, err: o.err}
	all := 0
	for _, x := range p.Past {
		if x.To == taxonomy.Active {
			all += x.Uses
		}
	}
	t.printf("readings at least\tcome back on the list\twith of their readings\twait off it\tthe list has\ttokens more a request\tcosts more\tof $%.2f a day\t\n", c.daily)
	for _, least := range levels {
		held := c.held(p, least)
		list := p.After(held)
		then, err := c.sizes(list)
		if err != nil {
			return err
		}
		back, carried := 0, 0
		for _, x := range p.Past {
			if x.To == taxonomy.Active && !held[x.ID] {
				back, carried = back+1, carried+x.Uses
			}
		}
		share := 100 * float64(carried) / float64(max(all, 1))
		cost, more, tokens, requests := 0.0, 0.0, 0.0, 0.0
		for _, r := range stats {
			a, b := now[r.Route], then[r.Route]
			if a == 0 || r.Done == 0 {
				continue
			}
			ratio := float64(b-a) / float64(a)
			u := provider.Usage{CacheReadTokens: int(ratio * float64(r.CacheReadTokens)), CacheWriteTokens: int(ratio * float64(r.CacheWriteTokens))}
			if r.CacheReadTokens+r.CacheWriteTokens == 0 {
				u.InputTokens = int(float64(int64(b-a)*r.Done) / provider.PrefixBytesPerToken)
			}
			cost += r.CostUSD
			more += provider.Pricing(c.cfg.Pricing).Cost(c.cfg.Routes[r.Route].Model, u, r.Lane == core.LaneBatch)
			tokens += float64(u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens)
			requests += float64(r.Done)
		}
		mark := ""
		if least == c.least {
			mark = "  <- --min-readings"
		}
		if cost == 0 {
			a, b := now[core.RouteComment], then[core.RouteComment]
			t.printf("%d\t%d\t%.1f%%\t%d\t%d\t%.0f\t?\t?\t%s\n", least, back, share, len(held), len(list), float64(b-a)/provider.PrefixBytesPerToken, mark)
			continue
		}
		t.printf("%d\t%d\t%.1f%%\t%d\t%d\t%.0f\t%.1f%%\t$%.2f\t%s\n", least, back, share, len(held), len(list), tokens/requests, 100*more/cost, c.daily*more/(cost+more), mark)
	}
	if t.err != nil {
		return t.err
	}
	return tw.Flush()
}

// sizes gives the bytes of the system prompt and the schema of each route
// that carries the list.
func (c *pastTopics) sizes(list []taxonomy.Decided) (map[string]int, error) {
	tax, err := taxonomy.Build("planned", list)
	if err != nil {
		return nil, err
	}
	parts := prompt.MediaParts{Screenshots: c.cfg.Media.Screenshots.Enabled, NewsCards: c.cfg.Media.NewsCards.Enabled,
		LogoTypes: c.cfg.Media.LogoTypes.Enabled}
	size := func(system string, schema map[string]any) int {
		b, _ := json.Marshal(schema)
		return len(system) + len(b)
	}
	form := pipeline.FormOf(&c.cfg)
	system := prompt.TextSystem(tax, form)
	text := size(system, prompt.TextSchema(tax, false, form))
	media := size(prompt.MediaSystem(tax, parts), prompt.MediaSchema(tax, parts))
	return map[string]int{core.RouteComment: text, core.RoutePost: size(system, prompt.TextSchema(tax, true, form)),
		core.RouteEscalation: text, core.RouteAudit: text, core.RouteImage: media, core.RouteVideo: media}, nil
}
