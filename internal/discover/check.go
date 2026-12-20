package discover

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	contracts "github.com/abdullah95k/securebrand-contracts"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// The model check (REQ-027, PR 2): the candidates, and the rejected and
// accepted terms due again, go to the model on the keywords route, up to
// PerRequest at a time, with their group's keywords, their evidence and a
// few extracts from the items analysis reads. Every decision is kept.

const (
	// scoreItems: a term's evidence is 1 - e^(-items/scoreItems).
	scoreItems = 20
	// skippedRetry: a term the model left out is asked again this long
	// after.
	skippedRetry = 6 * time.Hour
	// outputPerTerm: the estimated output tokens of one term's answer.
	outputPerTerm = 80
	// maxGroupsShown: past this many groups, a request shows only its
	// terms' groups; below it, every group, with a few keywords each.
	maxGroupsShown = 40
	otherKeywords  = 3
)

// Score is a term's score: the model's relevance times its evidence.
func Score(relevance float64, items int) float64 {
	return relevance * (1 - math.Exp(-float64(items)/scoreItems))
}

// Accepted: the model accepts the term with a relevance of at least min,
// and it is neither generic, spam nor unsafe.
func Accepted(d prompt.DiscoverDecision, minRelevance float64) bool {
	return d.Accept && d.Relevance >= minRelevance && !d.Generic && !d.Spam && !d.Unsafe
}

type termRef = [2]string // group, term key

// check asks the model about the terms due, while the budget and the
// provider allow. It needs the matcher only for the extracts.
func (j *Job) check(ctx context.Context, now, day time.Time, run *Run, mt func() (*Matcher, []string, error)) error {
	c := j.Cfg
	due, err := j.Store.DiscoveryDue(ctx, now, day, c.EvidenceFactor, c.PerRequest*c.MaxRequests)
	if err != nil || len(due) == 0 {
		return err
	}
	if !j.Providers.Available(j.Route.Provider) {
		if !j.downLogged {
			slog.Warn("analysis: keyword discovery check deferred, provider unavailable", "provider", j.Route.Provider, "terms", len(due))
			j.downLogged = true
		}
		ametrics.DiscoveryChecks.WithLabelValues("deferred").Add(float64(len(due)))
		run.Deferred += len(due)
		return nil
	}
	j.downLogged = false
	kws, err := j.Store.DiscoveryKeywords(ctx)
	if err != nil {
		return err
	}
	var reg *entities.Registry
	if j.Entities != nil {
		reg = j.Entities()
	}
	extracts := map[termRef][]string{}
	if c.Snippets > 0 {
		m, tracked, err := mt()
		if err != nil {
			return err
		}
		if m != nil {
			if extracts, err = j.extracts(ctx, day, due, m, tracked); err != nil {
				return err
			}
		}
	}
	groups := groupsShown(kws, reg)
	for i := 0; i < len(due); i += c.PerRequest {
		chunk := due[i:min(i+c.PerRequest, len(due))]
		more, err := j.ask(ctx, now, chunk, groups, extracts, reg, run)
		if err != nil {
			return err
		}
		if !more {
			ametrics.DiscoveryChecks.WithLabelValues("deferred").Add(float64(len(due) - i))
			run.Deferred += len(due) - i
			return nil
		}
	}
	return nil
}

// groupsShown lists every keyword group with its keywords (the listed ones
// first, then the variants), and its entity's name and type when the group
// is an entity of the registry.
func groupsShown(kws []store.GroupKeyword, reg *entities.Registry) []prompt.DiscoverGroup {
	byGroup := map[string]*prompt.DiscoverGroup{}
	var order []string
	seen := map[string]bool{}
	sorted := append([]store.GroupKeyword(nil), kws...)
	sort.SliceStable(sorted, func(a, b int) bool { return !sorted[a].Variant && sorted[b].Variant })
	for _, k := range sorted {
		g := byGroup[k.Group]
		if g == nil {
			g = &prompt.DiscoverGroup{ID: k.Group}
			if reg != nil {
				if e, ok := reg.Get(k.Group); ok {
					g.Name, g.Type = e.Name, e.Type
				}
			}
			byGroup[k.Group] = g
			order = append(order, k.Group)
		}
		if f := contracts.FoldKeyword(k.Spelling); f != "" && !seen[k.Group+"\x00"+f] {
			seen[k.Group+"\x00"+f] = true
			g.Keywords = append(g.Keywords, k.Spelling)
		}
	}
	sort.Strings(order)
	out := make([]prompt.DiscoverGroup, len(order))
	for i, g := range order {
		out[i] = *byGroup[g]
	}
	return out
}

// ask runs one request. It reports false when the pass should stop: the
// budget is reached or the request failed (the terms wait for the next
// pass).
func (j *Job) ask(ctx context.Context, now time.Time, chunk []store.DueTerm, all []prompt.DiscoverGroup,
	extracts map[termRef][]string, reg *entities.Registry, run *Run) (bool, error) {
	rc := j.Route
	in := make([]prompt.DiscoverInput, len(chunk))
	mine := map[string]bool{}
	for i, t := range chunk {
		in[i] = prompt.DiscoverInput{ID: prompt.TermID(i), Term: t.Spelling, Kind: t.Kind, Group: t.Group, Items: t.Items,
			Authors: t.Authors, Sources: t.Sources, Trend: t.Trend, Extracts: extracts[termRef{t.Group, t.Term}]}
		if t.Entity != "" {
			in[i].Entity = t.Spelling
			if reg != nil {
				if e, ok := reg.Get(t.Entity); ok {
					in[i].Entity, in[i].Type = e.Name, e.Type
				}
			}
		}
		mine[t.Group] = true
	}
	var groups []prompt.DiscoverGroup
	var ids []string
	for _, g := range all {
		switch {
		case mine[g.ID]:
		case len(all) <= maxGroupsShown:
			g.Keywords = g.Keywords[:min(len(g.Keywords), otherKeywords)]
		default:
			continue
		}
		groups = append(groups, g)
		ids = append(ids, g.ID)
	}
	req := provider.Request{ID: uuid.NewString(), Model: rc.Model, System: prompt.DiscoverSystem, User: prompt.DiscoverUser(groups, in),
		Schema: prompt.DiscoverSchema(), SchemaName: "discovered_keywords", MaxTokens: rc.MaxTokens, Effort: rc.Effort, Thinking: rc.Thinking}
	est := j.Pricing.Estimate(rc.Model, len(req.System), len(req.User), 0, len(chunk)*outputPerTerm, false).HitUSD
	if j.Allow != nil {
		ok, err := j.Allow(ctx, core.RouteKeywords, est)
		if err != nil {
			return false, err
		}
		if !ok {
			slog.Info("analysis: keyword discovery check deferred, budget reached")
			return false, nil
		}
	}
	start := time.Now()
	run.Requests++
	resp, err := j.Providers.Complete(ctx, rc.Provider, req)
	if err != nil {
		ametrics.DiscoveryChecks.WithLabelValues("failed").Add(float64(len(chunk)))
		run.Failed += len(chunk)
		// Counts only: the terms are not logged.
		slog.Warn("analysis: keyword discovery check failed; asked again at the next pass", "terms", len(chunk), "err", err)
		return false, nil
	}
	cost := j.Pricing.Cost(rc.Model, resp.Usage, false)
	j.record(ctx, req.ID, len(chunk), resp, cost, time.Since(start))
	var got map[string]prompt.DiscoverDecision
	if !resp.Refused {
		if got, err = prompt.ParseDiscover(resp.Text, in, ids); err != nil {
			slog.Warn("analysis: keyword discovery answer unusable; asked again later", "terms", len(chunk), "err", err)
		}
	}
	var ds []store.DiscoveryDecision
	var skipped []termRef
	for i, t := range chunk {
		d, ok := got[in[i].ID]
		if !ok {
			skipped = append(skipped, termRef{t.Group, t.Term})
			continue
		}
		accepted := Accepted(d, j.Cfg.MinRelevance)
		kid := contracts.KeywordID(d.Group, d.Language, t.Spelling)
		if !contracts.ValidKeywordID(kid) {
			kid = ""
		}
		ds = append(ds, store.DiscoveryDecision{Group: t.Group, Term: t.Term, ToGroup: d.Group, Entity: t.Entity, Accept: d.Accept,
			Accepted: accepted, Relevance: d.Relevance, Generic: d.Generic, Spam: d.Spam, Unsafe: d.Unsafe, Ambiguous: d.Ambiguous,
			Language: d.Language, Script: d.Script, Reason: d.Reason, Items: t.Items, Authors: t.Authors, Sources: t.Sources,
			Trend: t.Trend, KeywordID: kid, Score: Score(d.Relevance, t.Items)})
		outcome := "rejected"
		switch {
		case accepted && d.Group != t.Group:
			outcome = "moved"
			run.Accepted++
		case accepted:
			outcome = "accepted"
			run.Accepted++
		default:
			run.Rejected++
		}
		ametrics.DiscoveryChecks.WithLabelValues(outcome).Inc()
	}
	rid, _ := uuid.Parse(req.ID)
	if err := j.Store.RecordDiscoveryDecisions(ctx, store.DecisionMeta{At: now, Model: rc.Model, Prompt: prompt.DiscoverPromptVersion,
		Request: rid, AskAgainAfter: j.Cfg.AskAgainAfter, RecheckAfter: j.Cfg.RecheckAfter}, ds); err != nil {
		return false, err
	}
	if len(skipped) > 0 {
		ametrics.DiscoveryChecks.WithLabelValues("skipped").Add(float64(len(skipped)))
		run.Skipped += len(skipped)
		if err := j.Store.DeferDiscovery(ctx, skipped, now.Add(skippedRetry)); err != nil {
			return false, err
		}
	}
	return true, nil
}

// record logs the call as a provider request on the keywords route, so
// the day's spend and the route's budget line include it. The references
// are numbers, not the terms.
func (j *Job) record(ctx context.Context, id string, n int, resp *provider.Response, cost float64, lat time.Duration) {
	rc := j.Route
	rid, _ := uuid.Parse(id)
	refs := make([]string, n)
	hashes := make([][]byte, n)
	for i := range refs {
		refs[i], hashes[i] = "discover:"+strconv.Itoa(i+1), []byte{}
	}
	if err := j.Store.StartRequest(ctx, store.RequestRow{ID: rid, Route: core.RouteKeywords, Lane: core.LaneRealtime, Provider: rc.Provider,
		Model: rc.Model, ContentIDs: refs, InputHashes: hashes, EstCostUSD: cost}); err != nil {
		slog.Warn("analysis: keyword discovery request not recorded", "err", err)
		return
	}
	if _, err := j.Store.WriteResults(ctx, nil, store.RequestOutcome{ID: rid, Provider: rc.Provider, Model: rc.Model,
		Usage:   [4]int{resp.Usage.InputTokens, resp.Usage.OutputTokens, resp.Usage.CacheReadTokens, resp.Usage.CacheWriteTokens},
		CostUSD: cost, LatencyMS: int(lat.Milliseconds())}); err != nil {
		slog.Warn("analysis: keyword discovery request not closed", "err", err)
	}
	ametrics.CostUSD.WithLabelValues(rc.Model, core.RouteKeywords).Add(cost)
}

var errEnough = errors.New("enough extracts")

// extracts finds up to Snippets extracts per due term, from the items of
// its group analysis reads (never a comment held unread), the latest day
// first, back SnippetDays days.
func (j *Job) extracts(ctx context.Context, day time.Time, due []store.DueTerm, m *Matcher, tracked []string) (map[termRef][]string, error) {
	c := j.Cfg
	out := map[termRef][]string{}
	want := map[string]map[string]string{} // group -> term key -> spelling
	missing := 0
	for _, t := range due {
		if want[t.Group] == nil {
			want[t.Group] = map[string]string{}
		}
		if _, ok := want[t.Group][t.Term]; !ok {
			want[t.Group][t.Term] = t.Spelling
			missing++
		}
	}
	for d := 0; d < c.SnippetDays && missing > 0; d++ {
		from, to := j.Store.DayBounds(day.AddDate(0, 0, -d))
		err := j.Store.ScanSnippetItems(ctx, from, to, tracked, func(si store.DiscoveryItem) error {
			it := Item(si)
			var terms []Term
			for _, g := range m.Match(it.Text, it.Mentioned) {
				w := want[g]
				if len(w) == 0 {
					continue
				}
				if terms == nil {
					terms, _ = itemTerms(it, m, c.MaxWords)
				}
				for _, t := range terms {
					sp, ok := w[t.Key]
					k := termRef{g, t.Key}
					if !ok || len(out[k]) >= c.Snippets {
						continue
					}
					s := Snippet(it.Text, it.Remove, sp, c.SnippetRunes)
					if s == "" || contains(out[k], s) {
						continue
					}
					out[k] = append(out[k], s)
					if len(out[k]) == c.Snippets {
						if missing--; missing == 0 {
							return errEnough
						}
					}
				}
			}
			return nil
		})
		if err != nil && !errors.Is(err, errEnough) {
			return nil, err
		}
	}
	return out, nil
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// Snippet is a short extract of a text for the model: tagged accounts,
// links, e-mail addresses and phone numbers masked, whitespace collapsed,
// at most n runes, starting a little before the term when the text writes
// it as spelled.
func Snippet(text string, remove []textnorm.Span, spelling string, n int) string {
	s := textnorm.MaskSpans(text, remove, "@…", nil)
	s = textnorm.MaskPII(textnorm.StripLinks(s))
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	needle := strings.TrimPrefix(spelling, "#")
	if i := strings.Index(s, needle); needle != "" && i >= 0 {
		if start := utf8.RuneCountInString(s[:i]) - n/4; start > 0 {
			s = "… " + string([]rune(s)[start:])
		}
	}
	return textnorm.Truncate(s, n)
}
