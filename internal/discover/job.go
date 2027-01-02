package discover

import (
	"context"
	"log/slog"
	"sort"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/registry"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// Candidate sources.
const (
	SourceHashtag = "hashtag"
	SourcePhrase  = "phrase"
	SourceRising  = "rising"
	SourceEntity  = "entity"
)

// States of a discovered term (analysis.discovered_keywords.state).
var States = []string{"candidate", "accepted", "active", "rejected", "expired", "blocked"}

// recentEntities: entities approved this long ago or less are candidates.
const recentEntities = 7 * 24 * time.Hour

// Job is the daily count and candidate pass (rollup role).
type Job struct {
	Store *store.Store
	Cfg   config.AnalysisDiscover
	// Entities returns the current registry snapshot: a group whose ID is a
	// tracked entity also matches the items mentioning it.
	Entities func() *entities.Registry
	// Now is the clock (time.Now when nil).
	Now func() time.Time

	// The model check, on the keywords route (none when Providers is
	// nil): its provider and model, pricing, and the budget (Allow checks
	// the day's and the route's before each request).
	Providers *registry.Registry
	Pricing   provider.Pricing
	Route     config.Route
	Allow     func(ctx context.Context, route string, est float64) (bool, error)

	waitLogged, downLogged, awayLogged bool
}

// Run counts one pass.
type Run struct {
	// Days counted in this pass, with their items and matched items.
	Days, Items, Matched int
	// Candidates written for the latest day: added and refreshed.
	Added, Refreshed int
	// Waiting: the owner's list is not there yet.
	Waiting bool
	// The model check: requests, terms accepted (here or in another
	// group), rejected, left out of the answer (skipped), in a failed
	// request, and put off to the next pass (budget or provider).
	Requests, Accepted, Rejected, Skipped, Failed, Deferred int
	// Settled: what the lifecycle changed.
	Settled store.Settled
	// Variants: how many became an everyday word for the collectors, or
	// stopped being one.
	Variants int
}

func (j *Job) now() time.Time {
	if j.Now != nil {
		return j.Now()
	}
	return time.Now()
}

// Latest is the last day that can be counted at now: a day is counted
// once it has ended (Iraq time) and Settle has passed.
func (j *Job) Latest(now time.Time) time.Time {
	t := now.In(j.Store.Loc).Add(-j.Cfg.Settle)
	return store.Date(time.Date(t.Year(), t.Month(), t.Day()-1, 0, 0, 0, 0, time.UTC))
}

// Run counts the days not yet counted, from BackfillDays before the latest
// day to the latest, then writes the candidates of the latest day once it
// is counted. Every pass then asks the model about the terms due (while
// the budget allows) and applies the lifecycle: caps, expiry, pins and
// blocks.
func (j *Job) Run(ctx context.Context) (Run, error) {
	var run Run
	now := j.now()
	latest := j.Latest(now)
	first := latest.AddDate(0, 0, -j.Cfg.BackfillDays)
	counted, err := j.Store.DiscoveryCounted(ctx, first, latest)
	if err != nil {
		return run, err
	}
	var m *Matcher
	var tracked []string
	built := false
	matcher := func() (*Matcher, []string, error) {
		if !built {
			var err error
			if m, tracked, err = j.matcher(ctx, now); err != nil {
				return nil, nil, err
			}
			built = true
		}
		return m, tracked, nil
	}
	if !counted[latest] {
		if _, _, err := matcher(); err != nil {
			return run, err
		}
		if m == nil {
			run.Waiting = true
			if !j.waitLogged {
				slog.Info("analysis: keyword discovery waits for the owner's list")
				j.waitLogged = true
			}
			return run, nil
		}
		j.waitLogged = false
		if err := j.count(ctx, first, latest, counted, m, tracked, &run); err != nil {
			return run, err
		}
	}
	if counted[latest] && j.Providers != nil {
		if err := j.check(ctx, now, latest, &run, matcher); err != nil {
			return run, err
		}
	}
	// After the check, so a term accepted in this pass is compared with the
	// others.
	if counted[latest] && j.Cfg.Everyday.Enabled {
		if err := j.compare(ctx, latest); err != nil {
			return run, err
		}
	}
	if run.Settled, err = j.Store.SettleDiscovered(ctx, now, store.Lifecycle{ExpireAfter: j.Cfg.ExpireAfter,
		MaxPerGroup: j.Cfg.MaxPerGroup, MaxActive: j.Cfg.MaxActive, Publish: j.Cfg.Publish, Everyday: j.Cfg.Everyday.Apply}); err != nil {
		return run, err
	}
	countSettled(run.Settled)
	// The variants the same way; once the rule is off, back to what the model
	// said.
	if run.Variants, err = j.Store.SettleVariants(ctx, j.Cfg.Everyday.Apply); err != nil {
		return run, err
	}
	return run, j.gauge(ctx)
}

// countSettled adds a lifecycle pass's changes to
// sb_analysis_discovered_keyword_changes_total.
func countSettled(st store.Settled) {
	for change, n := range map[string]int{"activated": st.Activated, "deactivated": st.Deactivated, "expired": st.Expired,
		"blocked": st.Blocked, "published": st.Published, "withdrawn": st.Withdrawn, "overrides": st.Overrides} {
		if n > 0 {
			ametrics.DiscoveryChanges.WithLabelValues(change).Add(float64(n))
		}
	}
}

// matcher builds the matcher from the owner's list, its variants and the
// entities approved lately, and lists the groups that are tracked
// entities. It returns a nil matcher when the list is not there yet.
func (j *Job) matcher(ctx context.Context, now time.Time) (*Matcher, []string, error) {
	kws, err := j.Store.DiscoveryKeywords(ctx)
	if err != nil || len(kws) == 0 {
		return nil, nil, err
	}
	ents, aliases, err := j.Store.RecentEntities(ctx, now.Add(-recentEntities))
	if err != nil {
		return nil, nil, err
	}
	in := make([]Keyword, len(kws))
	for i, k := range kws {
		in[i] = Keyword{ID: k.ID, Group: k.Group, Spelling: k.Spelling, Variant: k.Variant, Ambiguous: k.Ambiguous}
	}
	m := NewMatcher(in, ents, aliases)
	var tracked []string
	if j.Entities != nil {
		if reg := j.Entities(); reg != nil {
			for _, g := range m.Groups() {
				if e, ok := reg.Get(g); ok && e.Tracked {
					tracked = append(tracked, g)
				}
			}
		}
	}
	return m, tracked, nil
}

// count counts the days not counted, then writes the latest day's
// candidates once it is counted.
func (j *Job) count(ctx context.Context, first, latest time.Time, counted map[time.Time]bool, m *Matcher, tracked []string, run *Run) error {
	keys, err := j.Store.DiscoveredKeys(ctx)
	if err != nil {
		return err
	}
	for d := first; !d.After(latest); d = d.AddDate(0, 0, 1) {
		if counted[d] {
			continue
		}
		items, matched, written, err := j.countDay(ctx, d, m, tracked, keys)
		if err != nil {
			ametrics.DiscoveryDays.WithLabelValues("failed").Inc()
			return err
		}
		if written {
			run.Days++
			run.Items += items
			run.Matched += matched
			counted[d] = true
		}
	}
	if !counted[latest] {
		return nil
	}
	cs, err := j.Candidates(ctx, latest, m)
	if err != nil {
		return err
	}
	added, err := j.Store.UpsertDiscoveryCandidates(ctx, latest, cs)
	if err != nil {
		return err
	}
	for i, ok := range added {
		outcome := "refreshed"
		if ok {
			outcome = "added"
			run.Added++
		} else {
			run.Refreshed++
		}
		ametrics.DiscoveryCands.WithLabelValues(cs[i].Source, outcome).Inc()
	}
	return nil
}

// countDay counts one day in two passes over its items: the matched items'
// terms per group, then the kept terms among all items. It returns false
// when the day was already written (by another replica).
func (j *Job) countDay(ctx context.Context, day time.Time, m *Matcher, tracked, discovered []string) (int, int, bool, error) {
	start := time.Now()
	from, to := j.Store.DayBounds(day)
	d := NewDay(j.Cfg.MaxWords, j.Cfg.MaxTermsInMemory)
	if err := j.Store.ScanDiscoveryItems(ctx, from, to, tracked, func(it store.DiscoveryItem) error {
		d.Add(Item(it), m)
		return nil
	}); err != nil {
		return 0, 0, false, err
	}
	rows := d.Rows(j.Cfg.MinDailyItems, j.Cfg.MaxDailyTerms)
	keys := append([]string(nil), discovered...)
	terms := make([]store.DiscoveryTerm, len(rows))
	for i, r := range rows {
		terms[i] = store.DiscoveryTerm{Group: r.Group, Kind: r.Kind, Term: r.Term, Items: r.Items, Authors: r.Authors,
			Sources: r.Sources, Spelling: r.Spelling, Entity: r.EntityID}
		keys = append(keys, r.Term)
	}
	// The running totals take every term with an item (D-095), and their
	// background too; the daily background table keeps only the day's
	// kept and discovered terms.
	kept := make(map[string]bool, len(keys))
	for _, k := range keys {
		kept[k] = true
	}
	all := d.Rows(1, j.Cfg.MaxDailyTotals)
	for _, r := range all {
		if !kept[r.Term] {
			keys = append(keys, r.Term)
		}
	}
	bg := NewBackground(keys, j.Cfg.MaxWords)
	if d.Matched > 0 {
		if err := j.Store.ScanDiscoveryItems(ctx, from, to, nil, func(it store.DiscoveryItem) error {
			bg.Add(Item(it))
			return nil
		}); err != nil {
			return 0, 0, false, err
		}
	}
	background := map[string]int{}
	for k, n := range bg.Terms {
		if n > 0 && kept[k] {
			background[k] = n
		}
	}
	totals := make([]store.DiscoveryTotal, len(all))
	for i, r := range all {
		totals[i] = store.DiscoveryTotal{DiscoveryTerm: store.DiscoveryTerm{Group: r.Group, Kind: r.Kind, Term: r.Term, Items: r.Items,
			Authors: r.Authors, Sources: r.Sources, Spelling: r.Spelling, Entity: r.EntityID}, Background: bg.Terms[r.Term]}
	}
	written, err := j.Store.WriteDiscoveryDay(ctx, store.DiscoveryDay{Day: day, Items: d.Items, Matched: d.Matched, Groups: d.Groups,
		Terms: terms, Background: background, Totals: totals, Seconds: time.Since(start).Seconds()})
	if err != nil || !written {
		return 0, 0, false, err
	}
	ametrics.DiscoveryDays.WithLabelValues("counted").Inc()
	ametrics.DiscoveryItems.WithLabelValues("all").Add(float64(d.Items))
	ametrics.DiscoveryItems.WithLabelValues("matched").Add(float64(d.Matched))
	// Counts only: neither the groups nor the terms are logged.
	slog.Info("analysis: keyword discovery counted a day", "day", day.Format(time.DateOnly), "items", d.Items, "matched", d.Matched,
		"groups", len(d.Groups), "terms", len(terms), "pruned", d.Pruned, "seconds", int(time.Since(start).Seconds()))
	return d.Items, d.Matched, true, nil
}

// Candidates returns the candidates of a counted day: per group, the
// terms seen that day that pass a source's thresholds (on their running
// totals, D-095; rising on the 7 days before), neither the owner's (nor a
// phrase holding one of the owner's terms) nor blocked, the most items
// first, at most MaxCandidates.
func (j *Job) Candidates(ctx context.Context, day time.Time, m *Matcher) ([]store.DiscoveryCandidate, error) {
	c := j.Cfg
	ws, before, err := j.Store.DiscoveryWindow(ctx, day, min(c.MinItems, c.MinEntityItems, c.RisingMinItems))
	if err != nil {
		return nil, err
	}
	blocked, err := j.Store.DiscoveryBlocked(ctx)
	if err != nil {
		return nil, err
	}
	baseline := before >= 7
	by := map[string][]store.DiscoveryCandidate{}
	for _, w := range ws {
		if m.Own(w.Term) || (w.Kind == KindPhrase && m.HoldsOwn(w.Term)) || blocked[""][w.Term] || blocked[w.Group][w.Term] {
			continue
		}
		lift := Lift(w)
		source := j.classify(w, lift, baseline)
		if source == "" {
			continue
		}
		var trend float64
		if w.Before > 0 {
			trend = float64(w.Today) / (float64(w.Before) / 7)
		}
		by[w.Group] = append(by[w.Group], store.DiscoveryCandidate{Group: w.Group, Kind: w.Kind, Term: w.Term, Source: source,
			Spelling: w.Spelling, Entity: w.Entity, Items: w.Items, Authors: w.Authors, Sources: w.Sources,
			Trend: trend, Lift: lift, Today: w.Today})
	}
	groups := make([]string, 0, len(by))
	for g := range by {
		groups = append(groups, g)
	}
	sort.Strings(groups)
	var out []store.DiscoveryCandidate
	for _, g := range groups {
		cs := by[g]
		sort.SliceStable(cs, func(a, b int) bool { return cs[a].Items > cs[b].Items })
		out = append(out, cs[:min(len(cs), c.MaxCandidates)]...)
	}
	return out, nil
}

// classify returns a term's source, or "" when it passes none:
//   - entity: an approved entity's name in at least MinEntityItems items
//     in all;
//   - rising (checked first, so a trending term says so): once the 7 days
//     before are counted, at least RisingMinItems items on the day and
//     RisingFactor times the 7 days' average, from MinSources sources in
//     all (a phrase also with MinLift);
//   - hashtag, phrase: MinItems items from MinAuthors authors and
//     MinSources sources in all, over every day counted (D-095: no
//     window); a phrase also MinLift times more common in the group's
//     items than in all items.
func (j *Job) classify(w store.WindowTerm, lift float64, baseline bool) string {
	c := j.Cfg
	switch w.Kind {
	case KindEntity:
		if w.Items >= c.MinEntityItems {
			return SourceEntity
		}
		return ""
	case KindHashtag, KindPhrase:
	default:
		return ""
	}
	liftOK := w.Kind == KindHashtag || lift >= c.MinLift
	if baseline && liftOK && w.Today >= c.RisingMinItems && w.Sources >= c.MinSources &&
		float64(w.Today) >= c.RisingFactor*float64(w.Before)/7 {
		return SourceRising
	}
	if liftOK && w.Items >= c.MinItems && w.Authors >= c.MinAuthors && w.Sources >= c.MinSources {
		if w.Kind == KindHashtag {
			return SourceHashtag
		}
		return SourcePhrase
	}
	return ""
}

// Lift is a term's share of its group's matched items over its share of
// all items, on the days it was seen (0 when unknown).
func Lift(w store.WindowTerm) float64 {
	if w.GroupItems <= 0 || w.AllItems <= 0 || w.Items <= 0 {
		return 0
	}
	bg := max(w.Background, w.Items)
	return (float64(w.Items) / float64(w.GroupItems)) / (float64(bg) / float64(w.AllItems))
}

// gauge sets the discovered terms per state.
func (j *Job) gauge(ctx context.Context) error {
	counts, err := j.Store.DiscoveredCounts(ctx)
	if err != nil {
		return err
	}
	by := map[string]int{}
	for _, c := range counts {
		by[c.State] += c.N
	}
	for _, s := range States {
		ametrics.Discovered.WithLabelValues(s).Set(float64(by[s]))
	}
	return nil
}
