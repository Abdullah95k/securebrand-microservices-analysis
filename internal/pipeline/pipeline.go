// Package pipeline turns queued items into stored analyses: it groups a
// thread's items into one request with the post as context, routes them to
// the configured model (real time or provider batch), applies the budget,
// falls back to another provider when the primary is down or refuses,
// validates answers, and writes results with escalation and audit
// follow-ups.
package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"maps"
	"math"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/registry"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// Pipeline is the analysis engine shared by the lanes.
type Pipeline struct {
	Store     *store.Store
	Providers *registry.Registry
	Cfg       config.Analysis
	Pricing   provider.Pricing
	Calib     map[string]*Calibration
	Budget    *Budget

	entities atomic.Pointer[entities.Registry]
	// down records since when a provider's batch API has been failing
	// (cleared by a successful submission).
	downMu sync.Mutex
	down   map[string]time.Time
	// paused is until when a route sends no batch (unanswered); under downMu.
	paused map[string]time.Time

	// tax is the topic list in use, with the prompts and schemas built
	// from it; the dynamic topic list swaps in new versions.
	tax atomic.Pointer[taxState]
	hot *HotAccounts
	// full are the accounts and posts whose comments are all read
	// (analysis.comments.full); nil when off.
	full *HotAccounts
	// followed are the pages and posts whose old comments stay on the list
	// (analysis.comments.old_waiting); nil when off.
	followed *HotAccounts
	// brand finds the owner's keywords tied to a tracked entity, and their
	// variants (SetBrandKeywords), for the comments always read.
	brand atomic.Pointer[brandKeywords]
	// names finds the names the portal's organisations follow (SetNames).
	names atomic.Pointer[store.NameFinder]
	now   func() time.Time
}

// New builds a pipeline.
func New(st *store.Store, providers *registry.Registry, tax *taxonomy.Taxonomy, cfg config.Analysis, calib map[string]*Calibration) *Pipeline {
	p := &Pipeline{Store: st, Providers: providers, Cfg: cfg, Pricing: provider.Pricing(cfg.Pricing), Calib: calib,
		now: time.Now, down: map[string]time.Time{}, paused: map[string]time.Time{}}
	p.SetTaxonomy(tax)
	var watchlists func(context.Context) ([]string, error)
	if cfg.Urgent.Watchlists && st != nil {
		watchlists = st.HotSources
	}
	p.hot = NewHotAccounts(append(append([]string{}, cfg.Urgent.HotAccounts...), cfg.Urgent.Sources...), watchlists, cfg.Urgent.Refresh)
	if cfg.Comments.Full.Enabled && st != nil {
		p.full = NewHotAccounts(nil, st.FullSet, time.Minute)
		p.full.what = "the set read in full"
	}
	if cfg.Comments.OldWaiting.SetAside && st != nil {
		p.followed = NewHotAccounts(nil, p.FollowedPages, time.Minute)
		p.followed.what = "the pages clients follow"
	}
	routeCaps := map[string]float64{}
	for name, r := range cfg.Routes {
		routeCaps[name] = r.DailyUSD
	}
	// The keyword variants' own budget line (analysis.keywords.route).
	if cfg.Keywords.File != "" {
		routeCaps[core.RouteKeywords] = cfg.Keywords.Route.DailyUSD
	}
	// The embeddings' line, when an outside provider makes them (D-094).
	if cfg.Embed.Enabled && cfg.Embed.Provider != "" {
		routeCaps[core.RouteEmbed] = cfg.Embed.DailyUSD
	}
	p.Budget = &Budget{Store: st, DailyUSD: cfg.Budget.DailyUSD, RouteUSD: routeCaps, UrgentExempt: cfg.Budget.UrgentExempt,
		HistoryShare: cfg.History.BudgetShare, MediaHistoryShare: cfg.Media.HistoryShare, Spread: cfg.Budget.Spread, Line: cfg.History.Line,
		Full: cfg.Comments.Full.Line}
	if cfg.Comments.SampleShare < 1 {
		// The sample waits behind the comments always read (owner D-093).
		p.Budget.SampleShare = cfg.Comments.SampleBudgetShare
	}
	p.entities.Store(entities.New(nil, nil, nil))
	return p
}

// taxState is a topic list with its prompts and schemas.
type taxState struct {
	tax         *taxonomy.Taxonomy
	text        *textAsk
	mediaSystem string
	mediaSchema map[string]any
}

// textAsk is what every request of a text route carries, for a topic list and a
// form of asking.
type textAsk struct {
	form         prompt.Form
	system       string
	schema, post map[string]any // post: with keywords
	// The schemas' sizes in JSON, for the cost estimate.
	schemaLen, postLen int
	// plain asks for everything but the comments under a video in which at least
	// spoken letters are said, without a word about what a post shows
	// (analysis.media_context.comments_speech). nil: this asks for all.
	plain  *textAsk
	spoken int
}

func newTextAsk(t *taxonomy.Taxonomy, f prompt.Form) *textAsk {
	a := &textAsk{form: f, system: prompt.TextSystem(t, f), schema: prompt.TextSchema(t, false, f), post: prompt.TextSchema(t, true, f)}
	a.schemaLen, a.postLen = schemaLen(a.schema), schemaLen(a.post)
	return a
}

// liveAsk is how the text routes ask now (Form), for a topic list.
func (p *Pipeline) liveAsk(t *taxonomy.Taxonomy) *textAsk {
	f, least := p.Form(), p.Cfg.MediaContext.CommentsSpeech
	a := newTextAsk(t, f)
	if f.CommentMedia && least > 0 {
		f.CommentMedia = false
		a.plain, a.spoken = newTextAsk(t, f), least
	}
	return a
}

// askedAs is the form in which an item was asked about. Under Form alone it
// isn't known: with comments_speech each request has its own, and one in a batch
// can be older than the settings. What a request was given of its posts' files is
// kept with it, also when that was none of them (sent.seen).
func (p *Pipeline) askedAs(s sent, it *core.Item) prompt.Form {
	f, told := p.Form(), len(s.seen) > 0
	if it.Kind == core.KindPost {
		f.PostMedia = told
		f.CommentMedia = f.CommentMedia && p.Cfg.MediaContext.CommentsSpeech == 0
		return f
	}
	f.CommentMedia = told
	return f
}

// FormOf is how the text routes ask, as configured.
func FormOf(c *config.Analysis) prompt.Form {
	return prompt.Form{IDs: prompt.TopicIDs(c.Topics.SchemaIDs), ShortNames: c.Topics.ShortNames,
		SkipEmpty: c.Answers.SkipEmpty, Threads: c.Grouping.PackItems > 0,
		CommentMedia: c.MediaContext.Comments, PostMedia: c.MediaContext.Posts}
}

// Form is FormOf the pipeline's settings.
func (p *Pipeline) Form() prompt.Form { return FormOf(&p.Cfg) }

// schemaLen is a schema's size in JSON (0 if it can't be encoded).
func schemaLen(s map[string]any) int {
	b, err := json.Marshal(s)
	if err != nil {
		return 0
	}
	return len(b)
}

// SetTaxonomy swaps in a topic list (a new version of the dynamic list).
// Prompts and schemas are rebuilt only when the version changes, so the
// cached system prompt stays byte-identical between versions.
func (p *Pipeline) SetTaxonomy(t *taxonomy.Taxonomy) {
	if cur := p.tax.Load(); cur != nil && cur.tax.Version == t.Version {
		return
	}
	p.tax.Store(&taxState{tax: t, text: p.liveAsk(t),
		mediaSystem: prompt.MediaSystem(t, p.MediaParts()), mediaSchema: prompt.MediaSchema(t, p.MediaParts())})
}

// Taxonomy returns the topic list in use.
func (p *Pipeline) Taxonomy() *taxonomy.Taxonomy { return p.tax.Load().tax }

// MediaParts are the optional questions asked about every image and video.
func (p *Pipeline) MediaParts() prompt.MediaParts { return MediaPartsOf(&p.Cfg.Media) }

// MediaPartsOf are those of these settings.
func MediaPartsOf(c *config.AnalysisMedia) prompt.MediaParts {
	return prompt.MediaParts{Screenshots: c.Screenshots.Enabled, NewsCards: c.NewsCards.Enabled, LogoTypes: c.LogoTypes.Enabled,
		Perceive: c.PerceiveOnly, NameMoods: c.PerceiveOnly && c.NameMoods}
}

// MediaPrompt returns the media system prompt and schema of the topic list
// in use, and the list itself.
func (p *Pipeline) MediaPrompt() (string, map[string]any, *taxonomy.Taxonomy) {
	st := p.tax.Load()
	return st.mediaSystem, st.mediaSchema, st.tax
}

// SetEntities swaps in a new registry snapshot.
func (p *Pipeline) SetEntities(r *entities.Registry) { p.entities.Store(r) }

// Entities returns the current registry snapshot.
func (p *Pipeline) Entities() *entities.Registry { return p.entities.Load() }

// Plan decides an ingested item's route, lane and priority. Urgent items
// go to the real-time lane (results within minutes): those from a hot-tier
// account (HotAccounts), and those mentioning an entity a client tracks.
// Everything else takes its route's lane: the half-price batch lane for
// posts and comments. History is never urgent: an item published more than
// history.after before its collector saw it, or one the collector marks as
// a backfill (core.Item.Backfill), takes the batch lane at the last
// priority, so a claim takes everything else waiting before it (the master,
// 11 Nov: live first; 23 Dec: by its age, since a first read of an account
// brings weeks of posts that no collector but YouTube's marks).
//
// It also says why a comment is always read (owner D-093), if it is: it
// names a tracked entity, or a keyword tied to one (brand), or its post's
// account is in the hot tier (hot). The store decides the rest: the top
// comments, the sample, or held. A post is always read (post).
//
// A new comment of the set read in full (analysis.comments.full) is always
// read too, with reason hot, but in its route's lane, not in real time. An old
// one isn't by this: it is held as others are, and read from the set's own
// money (Plan.Full).
func (p *Pipeline) Plan(it *core.Item) store.Plan {
	route := core.RouteFor(it, p.Cfg.Grouping.PostShortChars)
	lane := p.Cfg.Routes[route].Lane
	if lane == "" {
		lane = core.LaneBatch
	}
	pl := store.Plan{Route: route, Lane: lane, Priority: core.PriorityNormal}
	comment := it.Kind != core.KindPost
	hot := p.hot.Hot(it.SourceID)
	tracked := (comment || p.Cfg.Urgent.TrackedEntities) && p.trackedHit(it.Text)
	seen := it.ObservedAt
	if seen.IsZero() {
		seen = p.now()
	}
	switch {
	case it.Backfill || core.IsHistory(it.CreatedAt, seen, p.Cfg.History.After):
		pl.Lane, pl.Priority = core.LaneBatch, core.PriorityHistory
	case hot || (p.Cfg.Urgent.TrackedEntities && tracked):
		pl.Lane, pl.Priority = core.LaneRealtime, core.PriorityUrgent
	}
	c := p.Cfg.Comments
	switch {
	case !comment:
		pl.Read = core.ReadPost
	case tracked && (c.AlwaysBrand || p.Cfg.Urgent.TrackedEntities):
		pl.Read = core.ReadBrand
	case c.AlwaysBrand && p.brand.Load().hit(it.Text):
		pl.Read = core.ReadBrand
	case hot:
		pl.Read = core.ReadHot
	}
	if comment && (p.full.Hot(it.SourceID) || p.full.Hot(it.ThreadID)) {
		pl.Full = true
		if pl.Read == "" && pl.Priority != core.PriorityHistory {
			pl.Read = core.ReadHot
		}
	}
	if f := p.names.Load(); comment && f.Len() > 0 {
		pl.Looked, pl.Names = true, f.Find(it.Text)
		pl.ReadNames = f.Readable(pl.Names)
	}
	if m := p.Cfg.MediaContext; !comment && (m.Posts && m.Wait > 0 || it.TitleOnly && p.Cfg.Batch.TitleWait > 0) {
		pl.Client = p.full.Hot(it.SourceID) || p.namesClient(it.Text)
	}
	return pl
}

// namesClient reports whether text names what a client follows: a tracked
// entity, a keyword tied to one, or a name of a portal's organisation that
// comments may be read for. Alerts look at a post's reading, so such a post
// doesn't wait for its description, and for its files only as long as clients'
// posts do.
func (p *Pipeline) namesClient(text string) bool {
	if p.trackedHit(text) || p.brand.Load().hit(text) {
		return true
	}
	f := p.names.Load()
	return len(f.Readable(f.Find(text))) > 0
}

// FollowedPages lists the pages and posts whose comments are never taken off the
// list: the store's, and the hot ones of the settings.
func (p *Pipeline) FollowedPages(ctx context.Context) ([]string, error) {
	ids, err := p.Store.FollowedPages(ctx)
	if err != nil {
		return nil, err
	}
	for _, id := range append(append([]string{}, p.Cfg.Urgent.HotAccounts...), p.Cfg.Urgent.Sources...) {
		ids = append(ids, core.AccountForms(id)...)
	}
	return ids, nil
}

// NamesFollowed says whether a text names what a client follows: a tracked
// brand, a keyword tied to one, or any name of the portal's list, also one that
// no comment is read for.
func (p *Pipeline) NamesFollowed(text string) bool {
	return p.trackedHit(text) || p.brand.Load().hit(text) || len(p.names.Load().Find(text)) > 0
}

// OldStays says whether an old comment is read as ever
// (analysis.comments.old_waiting.set_aside): one on a page clients follow, or
// that names what they follow.
func (p *Pipeline) OldStays(it *core.Item) bool {
	return p.followed.Hot(it.SourceID) || p.followed.Hot(it.ThreadID) || p.NamesFollowed(it.Text)
}

// HoldsOld says whether an old comment that comes is held unread, though the
// sample would take it: any but those that stay, and none before the lists that
// say so are here.
func (p *Pipeline) HoldsOld(it *core.Item) bool {
	return !p.OldStays(it) && p.followed.Loaded() && p.names.Load() != nil
}

// SetNames swaps in the names the portal's organisations follow (D-112):
// comments are counted by them, and read by those that are read
// (store.Plan.Names, ReadNames).
func (p *Pipeline) SetNames(f *store.NameFinder) { p.names.Store(f) }

// Names gives the names comments are looked through for (nil: none yet).
func (p *Pipeline) Names() *store.NameFinder { return p.names.Load() }

// routing says why an item takes its lane, as the alert engine reads it:
// urgent_source (a hot-tier account), tracked_entity, or normal; and the
// tracked entities its text mentions.
func (p *Pipeline) routing(it *core.Item) (routing string, tracked, keyword []string) {
	seen := map[string]bool{}
	for _, m := range p.Entities().Find(it.Text) {
		if m.Ambiguous || seen[m.EntityID] {
			continue
		}
		seen[m.EntityID] = true
		keyword = append(keyword, m.EntityID)
		if m.Tracked {
			tracked = append(tracked, m.EntityID)
		}
	}
	switch {
	case p.hot.Hot(it.SourceID):
		return "urgent_source", tracked, keyword
	case p.Cfg.Urgent.TrackedEntities && len(tracked) > 0:
		return "tracked_entity", tracked, keyword
	}
	return "normal", tracked, keyword
}

// Found sets what routing says of an item, for a stored result that goes out
// again: none of it is stored.
func (p *Pipeline) Found(it *core.Item, prov *core.Provenance) {
	prov.Routing, prov.MatchedEntityIDs, prov.KeywordEntityIDs = p.routing(it)
}

// Named are the names of our list that stand clearly in an item's own text
// (entities.Registry.Named), whether the model named them or not. account is
// the name of the account it is on. A tagged person isn't taken for a public
// one of the same name.
func (p *Pipeline) Named(it *core.Item, account string) []entities.Entity {
	reg := p.Entities()
	out := reg.Named(it.Text, account)
	if len(out) > 0 && len(it.RemoveSpans) > 0 {
		own := reg.Named(textnorm.MaskSpans(it.Text, it.RemoveSpans, textnorm.TagPlaceholder, nil), account)
		out = slices.DeleteFunc(out, func(e entities.Entity) bool {
			return e.Type == "person_public" && !slices.ContainsFunc(own, func(o entities.Entity) bool { return o.ID == e.ID })
		})
	}
	for _, e := range out {
		ametrics.NamedEntities.WithLabelValues(it.Platform, e.Type).Inc()
	}
	return out
}

func (p *Pipeline) trackedHit(text string) bool {
	for _, m := range p.Entities().Find(text) {
		if m.Tracked && !m.Ambiguous {
			return true
		}
	}
	return false
}

// group is the items of one request, in prompt order.
type group struct {
	route  string
	items  []core.Item
	urgent bool
	// priority is its most urgent item's (core.PriorityUrgent first), for
	// the order a batch round sends its requests in (turns). old is, for a
	// request of old items, the first of their places in line
	// (store.Claimed.Old).
	priority, old int
	// sample: it has comments claimed before the others as the sample's
	// (store.Claimed.Sample).
	sample bool
	// prompted and chars are what grouping.max_items and max_chars limit: the
	// items shown to the model, and their text. alone: it is joined with no
	// other (packed).
	prompted, chars int
	alone           bool
	// shows is what the posts' pictures and videos show, by post, once Groups
	// has asked for it (nil: it hasn't).
	shows map[string]postShows
}

// Groups packs claimed items into requests: a thread's items together (up
// to grouping.max_items and max_chars), and an item retried after a
// failure of its own answer (store.ItemFault) alone, so one bad item
// cannot sink a group twice. An item back for another reason (never sent,
// errored or expired in its batch) groups as usual: until 11 Nov every
// retried item went alone, and the oldest backlog, almost all retried,
// went out one item a request. An item identical to
// one already packed for its thread joins that request as a follower
// (dedup.go) and counts toward neither limit.
//
// A request also carries no more items than its expected output fits:
// outputShare of the route's max_tokens at the route's measured output per
// item (outputCap).
//
// With grouping.pack_items, comments of several posts then share a request
// (packed).
func (p *Pipeline) Groups(ctx context.Context, route string, cs []store.Claimed) []group {
	return p.groups(ctx, route, cs, p.Cfg.Grouping.PackItems)
}

func (p *Pipeline) groups(ctx context.Context, route string, cs []store.Claimed, pack int) []group {
	maxItems, maxChars := min(p.Cfg.Grouping.MaxItems, p.outputCap(ctx, route)), p.Cfg.Grouping.MaxChars
	byThread := map[string][]store.Claimed{}
	var order []string
	var out []group
	// What a post shows fills a request as its text does.
	var shows map[string]postShows
	if route == core.RoutePost && p.Form().PostMedia {
		posts := make([]core.Item, len(cs))
		for i, c := range cs {
			posts[i] = c.Item
		}
		var err error
		if shows, err = p.shows(ctx, posts); err != nil {
			slog.Warn("analysis: what the posts show isn't known yet, asked again with each request", "err", err)
		}
	}
	for _, c := range cs {
		if soloRetry(c) {
			out = append(out, group{route: route, items: []core.Item{c.Item}, urgent: c.Priority == core.PriorityUrgent, priority: c.Priority, old: c.Old, alone: true})
			continue
		}
		key := c.Item.ThreadID
		switch {
		case route == core.RoutePost:
			// Long posts pack together, each with its page: a platform's own
			// only, so a request's money is one platform's (turns).
			key = "\x00posts:" + core.PlatformCode(c.Item.ContentID)
		case c.Item.Kind == core.KindPost:
			key = "\x00post:" + c.Item.SourceID // short or escalated posts: by page, for the page context
		}
		if _, ok := byThread[key]; !ok {
			order = append(order, key)
		}
		byThread[key] = append(byThread[key], c)
	}
	for _, key := range order {
		var g group
		chars := 0
		// Where each leader of this thread went: the index in out, or -1
		// while its group is still being filled.
		leader := map[string]int{}
		var open []string
		flush := func() {
			g.prompted, g.chars = len(open), chars
			g.alone = route != core.RouteComment || g.items[0].Kind == core.KindPost
			g.shows = shows
			out = append(out, g)
			for _, k := range open {
				leader[k] = len(out) - 1
			}
			g, chars, open = group{}, 0, nil
		}
		for _, c := range byThread[key] {
			urgent := c.Priority == core.PriorityUrgent
			k := ""
			if dedupRoute(route) && c.Item.Kind != core.KindPost {
				k = dupKey(&c.Item, c.Item.InputHash())
				if at, ok := leader[k]; ok {
					to := &g
					if at >= 0 {
						to = &out[at]
					}
					groupPriority(to, c)
					to.items = append(to.items, c.Item)
					to.urgent = to.urgent || urgent
					continue
				}
			}
			n := len([]rune(c.Item.Text)) + prompt.Letters(shows[c.Item.ContentID].list)
			if len(g.items) > 0 && (len(open) >= maxItems || chars+n > maxChars) {
				flush()
			}
			g.route = route
			groupPriority(&g, c)
			g.items = append(g.items, c.Item)
			g.urgent = g.urgent || urgent
			chars += n
			if k != "" && c.Item.Kind != core.KindPost {
				leader[k] = -1
			}
			open = append(open, k)
		}
		if len(g.items) > 0 {
			flush()
		}
	}
	if pack > 0 {
		out = packed(out, min(pack, maxItems), maxChars)
	}
	return out
}

// packLines is how many requests with room packed keeps open for each kind: a
// group that doesn't fit one may fit the next.
const packLines = 8

// packed joins small groups of comments into requests of up to limit items,
// each group still under its own post (build). Only what belongs together is
// joined: one platform's, so a request's money is one platform's, and of the
// same place in line (turns). A request stands where its first group stood.
func packed(gs []group, limit, maxChars int) []group {
	type line struct {
		platform      string
		urgent        bool
		priority, old int
	}
	open := map[line][]int{} // places in out of the requests with room
	out := gs[:0]
next:
	for _, g := range gs {
		if g.alone || g.prompted >= limit {
			out = append(out, g)
			continue
		}
		k := line{g.platform(), g.urgent, g.priority, g.old}
		for i, at := range open[k] {
			to := &out[at]
			if to.prompted+g.prompted > limit || to.chars+g.chars > maxChars {
				continue
			}
			to.items = append(to.items, g.items...)
			to.prompted, to.chars = to.prompted+g.prompted, to.chars+g.chars
			if to.prompted == limit {
				open[k] = slices.Delete(open[k], i, i+1)
			}
			continue next
		}
		out = append(out, g)
		if len(open[k]) == packLines { // the one open longest has the least room
			open[k] = slices.Delete(open[k], 0, 1)
		}
		open[k] = append(open[k], len(out)-1)
	}
	return out
}

// outputShare is the share of a route's max_tokens a request's expected
// output may fill: answers vary in length, and an answer cut off at
// max_tokens fails every item in it. On 11 Nov long posts went 13–14 a
// request (grouping.max_chars), needing over 1,100 output tokens each, and
// 9,344 were cut off at 16,000.
const outputShare = 0.6

// outputCap is the most items a request of the route can carry for its
// expected output, at the route's measured output tokens per item
// (Budget.Measure; DefaultOutPerItem without a measure), to fit outputShare
// of its max_tokens. At least 1.
func (p *Pipeline) outputCap(ctx context.Context, route string) int {
	limit := p.Cfg.Routes[route].MaxTokens
	per := p.Budget.Measure(ctx, route).OutPerItem
	if limit <= 0 || per <= 0 {
		return math.MaxInt
	}
	return max(1, int(outputShare*float64(limit)/per))
}

// soloRetry: the claimed item failed before because of its own answer, so
// it goes alone.
func soloRetry(c store.Claimed) bool { return c.Attempts >= 2 && store.ItemFault(c.LastError) }

// built is a request ready to send.
type built struct {
	req    provider.Request
	items  []core.Item
	hashes [][]byte
	// prompted counts the items shown to the model (the leaders).
	prompted int
	// schemaChars is the size of the request's schema in JSON (the
	// estimate prices it with the system prompt).
	schemaChars int
	// seen is how many of a post's pictures and videos went with each item
	// (nil: the settings give none).
	seen []int16
}

func (p *Pipeline) mask(s string) string {
	if p.Cfg.Privacy.MaskPII {
		return textnorm.MaskPII(s)
	}
	return s
}

// Outbound is text as it may leave the service: the names of tagged
// people hidden (privacy.mask_tagged_users; tagged registry entities such
// as brands stay), cut to limit runes (0 = whole), then phones and e-mails
// masked (privacy.mask_pii).
func (p *Pipeline) Outbound(text string, tags []textnorm.Span, limit int) string {
	if p.Cfg.Privacy.MaskTaggedUsers {
		text = textnorm.MaskSpans(text, tags, textnorm.TagPlaceholder, p.Entities().Known)
	}
	if limit > 0 {
		text = textnorm.Truncate(text, limit)
	}
	return p.mask(text)
}

func hints(ms []entities.Match) []prompt.Hint {
	out := make([]prompt.Hint, 0, len(ms))
	for _, m := range ms {
		out = append(out, prompt.Hint{ID: m.EntityID, Name: m.Name, Ambiguous: m.Ambiguous})
	}
	return out
}

// postHints are the names of our list in a post's text, and apart from them
// those found only in what its pictures and videos show, or only there by a
// clear name: in one list, a name in the picture took the place of one in the
// text (2 January 2027).
func postHints(reg *entities.Registry, text string, shows []prompt.Shown) (own, shown []prompt.Hint) {
	found := reg.Find(text)
	isClear := map[string]bool{}
	for _, m := range found {
		isClear[m.EntityID] = !m.Ambiguous
	}
	var more []entities.Match
	if len(shows) > 0 {
		for _, m := range reg.Find(prompt.ShownText(shows)) {
			if sure, ok := isClear[m.EntityID]; !ok || !sure && !m.Ambiguous {
				more = append(more, m)
			}
		}
	}
	return hints(found), hints(more)
}

// build renders a group's request: the thread's post and page as context
// (comment routes; each thread's own, when it holds several), each item's text
// (masked), its alias hints and its parent comment.
func (p *Pipeline) build(ctx context.Context, g group, model string) (built, error) {
	return p.buildAs(ctx, g, model, p.tax.Load().text)
}

func (p *Pipeline) buildAs(ctx context.Context, g group, model string, ask *textAsk) (built, error) {
	reg := p.Entities()
	b := built{items: g.items}
	for _, it := range g.items {
		b.hashes = append(b.hashes, it.InputHash())
	}
	lead := leaders(g.route, g.items, b.hashes)
	inGroup := map[string]int{}
	for i, it := range g.items {
		inGroup[it.ContentID] = lead[i]
	}
	if g.route != core.RoutePost {
		var need []string
		threads := map[string]bool{}
		for _, it := range g.items {
			if it.ThreadID != "" && !threads[it.ThreadID] {
				threads[it.ThreadID] = true
				need = append(need, it.ThreadID)
			}
			if it.Kind == core.KindReply && it.ParentID != "" && it.ParentID != it.ThreadID {
				if _, ok := inGroup[it.ParentID]; !ok {
					need = append(need, it.ParentID)
				}
			}
		}
		ctxItems, err := p.Store.ItemsByID(ctx, need)
		if err != nil {
			return b, err
		}
		// Posts are grouped by page: all of them are one thread, the first's.
		var parts []prompt.Thread
		part := map[string]int{}
		posts := allPosts(g.items)
		if posts && ask.plain != nil {
			ask = ask.plain
		}
		var shows map[string]postShows
		switch {
		case posts && ask.form.PostMedia:
			shows, err = p.shows(ctx, g.items)
		case !posts && ask.form.CommentMedia:
			var of []core.Item
			for id := range threads {
				if post, ok := ctxItems[id]; ok {
					of = append(of, post)
				}
			}
			shows, err = p.shows(ctx, of)
			if ask.plain != nil {
				maps.DeleteFunc(shows, func(_ string, s postShows) bool { return s.spoken() < ask.spoken })
				if len(shows) == 0 {
					shows, ask = nil, ask.plain
				}
			}
		}
		if err != nil {
			return b, err
		}
		if shows != nil {
			for _, it := range g.items {
				of := it.ThreadID
				if posts {
					of = it.ContentID
				}
				b.seen = append(b.seen, shows[of].files)
			}
		}
		for i, it := range g.items {
			if lead[i] != i {
				continue // a follower: gets its leader's answer
			}
			in := prompt.ItemInput{I: i, Kind: it.Kind, Text: p.Outbound(it.Text, it.RemoveSpans, 0), ReplyTo: -1, Hints: hints(reg.Find(it.Text))}
			if posts && len(shows[it.ContentID].list) > 0 {
				in.Shows = shows[it.ContentID].list
				in.Hints, in.ShowsHints = postHints(reg, it.Text, in.Shows)
			}
			if it.Kind == core.KindReply {
				if j, ok := inGroup[it.ParentID]; ok {
					in.ReplyTo = j
				} else if par, ok := ctxItems[it.ParentID]; ok {
					in.ParentText = p.Outbound(par.Text, par.RemoveSpans, 300)
				}
			}
			thread := it.ThreadID
			if posts {
				thread = ""
			}
			at, ok := part[thread]
			if !ok {
				var c prompt.Context
				if post, ok := ctxItems[it.ThreadID]; ok {
					c.Post = p.Outbound(post.Text, post.RemoveSpans, p.Cfg.Grouping.ContextChars)
					c.Page = post.SourceName
					if !posts {
						c.Shows = shows[post.ContentID].list
					}
				}
				if c.Page == "" && it.Kind == core.KindPost {
					c.Page = it.SourceName
				}
				if c.Page != "" {
					c.PageHints = hints(reg.Find(c.Page))
				}
				at = len(parts)
				part[thread] = at
				parts = append(parts, prompt.Thread{Context: c})
			}
			parts[at].Items = append(parts[at].Items, in)
			b.prompted++
		}
		b.req.User = prompt.TextThreads(parts)
		b.req.Schema, b.schemaChars = ask.schema, ask.schemaLen
		if posts && g.route != core.RouteComment {
			// escalated or audited long posts keep the model's keywords
			b.req.Schema, b.schemaChars = ask.post, ask.postLen
		}
	} else {
		if ask.plain != nil {
			ask = ask.plain
		}
		var inputs []prompt.ItemInput
		var shows map[string]postShows
		if ask.form.PostMedia {
			if shows = g.shows; shows == nil {
				var err error
				if shows, err = p.shows(ctx, g.items); err != nil {
					return b, err
				}
			}
			for _, it := range g.items {
				b.seen = append(b.seen, shows[it.ContentID].files)
			}
		}
		for i, it := range g.items {
			if lead[i] == i {
				// A request holds several pages' posts: each names its own.
				in := prompt.ItemInput{I: i, Kind: it.Kind, Text: p.Outbound(it.Text, it.RemoveSpans, 0), ReplyTo: -1,
					Page: it.SourceName, Shows: shows[it.ContentID].list}
				if !ask.form.Whole { // which is asked for no name
					in.Hints, in.ShowsHints = postHints(reg, it.Text, in.Shows)
					in.PageHints = hints(reg.Find(it.SourceName))
				}
				inputs = append(inputs, in)
			}
		}
		b.req.User = prompt.TextUser(prompt.Context{}, inputs)
		b.req.Schema, b.schemaChars = ask.post, ask.postLen
		b.prompted = len(inputs)
	}
	rc := p.Cfg.Routes[g.route]
	b.req.Model = model
	b.req.System = ask.system
	b.req.SchemaName = "items"
	b.req.MaxTokens = rc.MaxTokens
	b.req.Effort = rc.Effort
	b.req.Thinking = rc.Thinking
	return b, nil
}

func allPosts(items []core.Item) bool {
	for _, it := range items {
		if it.Kind != core.KindPost {
			return false
		}
	}
	return len(items) > 0
}

// estimate is the cost of a built request before it is sent: its system
// prompt and schema at the route's measured share read from the cache (the
// rest written to it; all of it in the worst case), its items, and their
// output at the route's measured tokens per item (Budget.Measure).
func (p *Pipeline) estimate(ctx context.Context, route string, b built, batch bool) (expected, worst float64) {
	m := p.Budget.Measure(ctx, route)
	out := int(math.Ceil(m.OutPerItem * float64(len(b.items))))
	e := p.Pricing.Estimate(b.req.Model, len(b.req.System)+b.schemaChars, len(b.req.User), len(b.req.Images), out, batch)
	return e.At(m.CacheHit), e.MissUSD
}

// sent identifies a request being answered.
type sent struct {
	id       uuid.UUID
	route    string
	lane     string
	provider string
	model    string
	fallback bool
	urgent   bool
	// seen is the request's built.seen.
	seen []int16
}

// handle validates an answer and stores it: valid items written (with
// escalation and audit follow-ups), missing or invalid ones released for a
// retry alone, a refusal of one item sent to the fallback or stored as
// refused.
func (p *Pipeline) handle(ctx context.Context, s sent, items []core.Item, hashes [][]byte, resp *provider.Response) error {
	var cost float64
	if !p.own(s.provider) {
		cost = p.Pricing.Cost(s.model, resp.Usage, s.lane == core.LaneBatch)
	}
	p.Budget.Add(s.route, cost)
	p.account(s, resp, cost)
	out := store.RequestOutcome{ID: s.id, Provider: s.provider, Model: s.model, Fallback: s.fallback,
		Usage:   [4]int{resp.Usage.InputTokens, resp.Usage.OutputTokens, resp.Usage.CacheReadTokens, resp.Usage.CacheWriteTokens},
		CostUSD: cost, LatencyMS: int(resp.Latency.Milliseconds()), MaxAttempts: p.Cfg.Limits.MaxAttempts}
	// Followers share their leader's answer (dedup.go).
	lead := leaders(s.route, items, hashes)
	var want []int
	for i := range items {
		if lead[i] == i {
			want = append(want, i)
		}
	}
	var results []store.ItemResult
	switch {
	case resp.Refused && len(want) == 1:
		ametrics.Refusals.WithLabelValues(s.route, s.model).Inc()
		if fb, ok := p.fallbackFor(s); ok {
			// One refused input: the fallback provider gets one chance.
			resp2, err := p.Providers.Complete(ctx, fb.provider, p.rebuildFor(ctx, &fb, items))
			if err == nil && !resp2.Refused {
				fb.id = s.id
				return p.handle(ctx, fb, items, hashes, resp2)
			}
		}
		per := cost / float64(len(items))
		for i := range items {
			results = append(results, p.result(s, i, items[i], hashes[i], core.Result{Refused: true, Sentiment: core.SentimentNeutral,
				Lang: "other", Dialect: "none", Script: "none", Intent: "other", Emotion: "none", Toxicity: "none"}, per))
		}
		out.Reason = "refused"
	case resp.Refused:
		ametrics.Refusals.WithLabelValues(s.route, s.model).Inc()
		ametrics.ItemsFailed.WithLabelValues(s.route, "refused").Add(float64(len(items)))
		out.Failed, out.Reason = ids(items), "refused: retried one by one"
	default:
		got, missing, probs, err := prompt.ParseText(resp.Text, want, p.Taxonomy(), p.Entities())
		p.repairs(s.route, probs)
		if err != nil {
			reason := "invalid"
			if resp.Truncated {
				reason = "truncated"
			}
			ametrics.ItemsFailed.WithLabelValues(s.route, reason).Add(float64(len(items)))
			out.Failed, out.Reason = ids(items), reason+": "+err.Error()
			break
		}
		failed := 0
		answered := 0
		for i := range items {
			if _, ok := got[lead[i]]; ok {
				answered++
			} else {
				out.Failed = append(out.Failed, items[i].ContentID)
				failed++
			}
		}
		if len(missing) > 0 {
			ametrics.ItemsFailed.WithLabelValues(s.route, "missing").Add(float64(failed))
			out.Reason = fmt.Sprintf("%d item(s) missing from the answer", failed)
		}
		per := cost / float64(max(answered, 1))
		for i := range items {
			r, ok := got[lead[i]]
			if !ok {
				continue
			}
			r.Entities = append([]core.Entity(nil), r.Entities...)
			prompt.Finish(&r, p.Outbound(items[i].Text, items[i].RemoveSpans, 0))
			results = append(results, p.result(s, i, items[i], hashes[i], r, per))
			if lead[i] != i {
				ametrics.Deduplicated.WithLabelValues(s.route).Inc()
			}
		}
	}
	if err := p.finishTopics(ctx, results); err != nil {
		return err
	}
	if err := p.nameOrigins(ctx, results); err != nil {
		return err
	}
	st, err := p.Store.WriteResults(ctx, results, out)
	if err != nil {
		return err
	}
	ametrics.Analyzed.WithLabelValues(s.route, s.model, "written").Add(float64(st.Written))
	ametrics.Analyzed.WithLabelValues(s.route, s.model, "stale").Add(float64(st.Stale))
	ametrics.Analyzed.WithLabelValues(s.route, s.model, "duplicate").Add(float64(st.Duplicate))
	p.candidates(ctx, results)
	return nil
}

// result builds a stored result of the request's item i: calibration,
// provenance, follow-ups.
func (p *Pipeline) result(s sent, i int, it core.Item, hash []byte, r core.Result, cost float64) store.ItemResult {
	if c := p.Calib[s.model]; c != nil {
		r.CalibratedConfidence = c.Apply(r.Confidence)
	} else {
		r.CalibratedConfidence = r.Confidence
	}
	form := p.askedAs(s, &it)
	ir := store.ItemResult{Item: it, Route: s.route, InputHash: hash, Result: r, CostUSD: cost, Audit: s.route == core.RouteAudit,
		Prov: core.Provenance{Provider: s.provider, Model: s.model, PromptVersion: form.PromptVersion(), TaxonomyVersion: p.Taxonomy().Version,
			SchemaVersion: form.SchemaVersion(), Route: s.route, Lane: s.lane, Fallback: s.fallback, AnalyzedAt: p.now().UTC(),
			RequestID: s.id.String()}}
	if i < len(s.seen) {
		ir.MediaSeen = &s.seen[i]
		countMedia(&it, s.seen[i])
	} else if p.Cfg.MediaContext.Comments && it.Kind != core.KindPost {
		countMedia(&it, 0) // its post says too little (comments_speech)
	}
	ir.Prov.Routing, ir.Prov.MatchedEntityIDs, ir.Prov.KeywordEntityIDs = p.routing(&it)
	if s.route == core.RouteComment || s.route == core.RoutePost {
		if p.escalate(r) {
			ir.FollowUps = append(ir.FollowUps, core.RouteEscalation)
			ametrics.FollowUps.WithLabelValues(core.RouteEscalation).Inc()
		}
		if a, ok := p.Cfg.Routes[core.RouteAudit]; ok && a.On() && Sampled(it.ContentID, a.SampleRate) && !r.Refused {
			ir.FollowUps = append(ir.FollowUps, core.RouteAudit)
			ametrics.FollowUps.WithLabelValues(core.RouteAudit).Inc()
		}
	}
	return ir
}

// escalate: a tracked entity is mentioned and the result is unsure,
// sarcastic or mixed.
func (p *Pipeline) escalate(r core.Result) bool {
	esc, ok := p.Cfg.Routes[core.RouteEscalation]
	if !ok || !esc.On() || r.Refused {
		return false
	}
	reg := p.Entities()
	tracked := false
	for _, e := range r.Entities {
		if ent, ok := reg.Get(e.ID); ok && ent.Tracked {
			tracked = true
			break
		}
	}
	return tracked && (r.CalibratedConfidence < esc.MinConfidence || r.Sarcasm || r.Sentiment == core.SentimentMixed)
}

// Sampled selects a deterministic share of content ids.
func Sampled(contentID string, rate float64) bool {
	if rate <= 0 {
		return false
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(contentID))
	return float64(h.Sum32()%1_000_000) < rate*1_000_000
}

func (p *Pipeline) fallbackFor(s sent) (sent, bool) {
	rc := p.Cfg.Routes[s.route]
	if s.fallback || rc.FallbackProvider == "" || !p.Providers.Has(rc.FallbackProvider) {
		return sent{}, false
	}
	return sent{id: s.id, route: s.route, lane: core.LaneRealtime, provider: rc.FallbackProvider, model: rc.FallbackModel,
		fallback: true, urgent: s.urgent, seen: s.seen}, true
}

// rebuildFor rebuilds a request for another model (fallback). More of its posts'
// files may be read by now, so s learns what this one is given.
func (p *Pipeline) rebuildFor(ctx context.Context, s *sent, items []core.Item) provider.Request {
	b, err := p.build(ctx, group{route: s.route, items: items}, s.model)
	if err != nil {
		slog.Warn("analysis: rebuild for fallback", "err", err)
	}
	b.req.ID, s.seen = s.id.String(), b.seen
	return b.req
}

func (p *Pipeline) account(s sent, resp *provider.Response, cost float64) {
	ametrics.Tokens.WithLabelValues(s.model, s.route, "input").Add(float64(resp.Usage.InputTokens))
	ametrics.Tokens.WithLabelValues(s.model, s.route, "output").Add(float64(resp.Usage.OutputTokens))
	ametrics.Tokens.WithLabelValues(s.model, s.route, "cache_read").Add(float64(resp.Usage.CacheReadTokens))
	ametrics.Tokens.WithLabelValues(s.model, s.route, "cache_write").Add(float64(resp.Usage.CacheWriteTokens))
	ametrics.CostUSD.WithLabelValues(s.model, s.route).Add(cost)
	if s.fallback {
		ametrics.Fallbacks.WithLabelValues(s.route).Inc()
	}
}

func (p *Pipeline) repairs(route string, pr prompt.Problems) {
	for k, v := range map[string]int{"invalid_topic": pr.InvalidTopics, "invalid_parent": pr.InvalidParents, "private_person": pr.PrivatePersons,
		"fixed_value": pr.FixedValues, "duplicate_item": pr.DuplicateItems, "unexpected_item": pr.UnexpectedItems,
		"cut_name": pr.CutNames, "cut_listed_name": pr.CutListed} {
		if v > 0 {
			ametrics.Repairs.WithLabelValues(route, k).Add(float64(v))
		}
	}
}

// finishTopics completes the results' topic lists before they are stored:
// the model's proposals of missing topics resolved into topic ids
// (deduplicated against the list, new ones as candidates), then "@<id>"
// for every linked entity the item is about. Audits never add topics.
func (p *Pipeline) finishTopics(ctx context.Context, rs []store.ItemResult) error {
	if p.Cfg.Topics.Dynamic {
		props := make([][]core.TopicProposal, len(rs))
		for i := range rs {
			if !rs[i].Audit {
				props[i] = rs[i].Result.NewTopics
			}
		}
		reg := p.Entities()
		ids, err := p.Store.ResolveTopics(ctx, props, func(name string) string { return reg.Link("", name) })
		if err != nil {
			return err
		}
		for i := range rs {
			rs[i].Result.Topics = addTopics(rs[i].Result.Topics, ids[i]...)
		}
	}
	for i := range rs {
		rs[i].Result.Topics = addTopics(rs[i].Result.Topics, EntityTopics(rs[i].Result.Entities)...)
		rs[i].Result.NewTopics = nil
	}
	return nil
}

// EntityTopics are the "@<entity id>" topics of an item's linked entities
// (brands, organisations, public figures, positions, places, events,
// products, media outlets).
func EntityTopics(ents []core.Entity) []string {
	var out []string
	for _, e := range ents {
		if e.ID == "" || e.Type == "person_private" || e.Type == "other" {
			continue
		}
		out = append(out, "@"+e.ID)
	}
	return out
}

// addTopics appends topics not yet in the list, up to maxTopics in all.
func addTopics(list []string, add ...string) []string {
	for _, t := range add {
		if len(list) >= maxTopics {
			break
		}
		dup := false
		for _, x := range list {
			dup = dup || x == t
		}
		if !dup {
			list = append(list, t)
		}
	}
	return list
}

// maxTopics caps an item's topics: the model's (up to prompt.MaxTopics),
// new ones and entity topics.
const maxTopics = 24

// candidates sends unlinked entity names to the review queue (best effort).
func (p *Pipeline) candidates(ctx context.Context, rs []store.ItemResult) {
	var cs []store.Candidate
	reg := p.Entities()
	for _, r := range rs {
		for _, e := range r.Result.Entities {
			// A generic name ("رئيس الوزراء" meaning another country's) is
			// not a new entity to review.
			if e.ID == "" && e.Type != "person_private" && e.Type != "other" && !reg.Ambiguous(e.Name) {
				cs = append(cs, store.Candidate{Surface: e.Name, Type: e.Type, ContentID: r.Item.ContentID})
			}
		}
	}
	if err := p.Store.AddCandidates(ctx, cs); err != nil {
		slog.Warn("analysis: entity candidates", "err", err)
	}
}

func ids(items []core.Item) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.ContentID
	}
	return out
}

// unavailableWait is how long items wait whose provider couldn't be reached.
const unavailableWait = 2 * time.Minute

// affords reports whether the day's money is there for a request's fallback.
// Only after a server of our own is that still to be asked: nothing was, for the
// request to it.
func (p *Pipeline) affords(ctx context.Context, g group, b built, s, fb sent) bool {
	if !p.own(s.provider) || p.own(fb.provider) {
		return true
	}
	b.req.Model = fb.model
	est, _ := p.estimate(ctx, g.route, b, false)
	ok, err := p.Budget.AllowAt(ctx, g.route, est, g.priority)
	return ok && err == nil
}

// RunGroup analyses one group in real time: budget, primary (or the
// fallback when the primary's circuit is open or it fails), validation and
// storage.
func (p *Pipeline) RunGroup(ctx context.Context, g group, lane string) error {
	rc := p.Cfg.Routes[g.route]
	s := sent{id: uuid.New(), route: g.route, lane: core.LaneRealtime, provider: rc.Provider, model: rc.Model, urgent: g.urgent}
	if p.Providers.NoCredit(rc.Provider) {
		return p.Store.ReleaseUnsent(ctx, ids(g.items), g.route, registry.CreditRetry)
	}
	if !p.Providers.Available(rc.Provider) {
		if fb, ok := p.fallbackFor(s); ok {
			s = fb
		}
	}
	// notSent is for an end of the process before the request: the items go back
	// at once, not when their lease ends.
	notSent := func(err error) error {
		if ctx.Err() != nil {
			err = errors.Join(err, p.Store.ReleaseUnsent(context.WithoutCancel(ctx), ids(g.items), g.route, 0))
		}
		return err
	}
	b, err := p.build(ctx, g, s.model)
	if err != nil {
		return notSent(err)
	}
	b.req.ID = s.id.String()
	s.seen = b.seen
	var est, worst float64
	if !p.own(s.provider) {
		est, worst = p.estimate(ctx, g.route, b, false)
		if ok, err := p.Budget.AllowAt(ctx, g.route, est, g.priority); err != nil || !ok {
			if err == nil {
				err = p.Store.ReleaseUnsent(ctx, ids(g.items), g.route, p.Budget.Wait(g.route, 10*time.Minute))
			}
			return err
		}
	}
	if err := p.Store.StartRequest(ctx, store.RequestRow{ID: s.id, Route: g.route, Lane: core.LaneRealtime, Provider: s.provider,
		Model: s.model, Fallback: s.fallback, ContentIDs: ids(b.items), InputHashes: b.hashes, MediaSeen: b.seen,
		EstCostUSD: est, EstMaxUSD: worst}); err != nil {
		return notSent(err)
	}
	start := p.now()
	resp, err := p.Providers.Complete(ctx, s.provider, b.req)
	if err != nil && provider.Retryable(err) {
		if fb, ok := p.fallbackFor(s); ok && p.affords(ctx, g, b, s, fb) {
			ametrics.Requests.WithLabelValues(s.provider, s.model, lane, "error").Inc()
			s = fb
			resp, err = p.Providers.Complete(ctx, s.provider, p.rebuildFor(ctx, &s, b.items))
		}
	}
	if err != nil {
		ametrics.Requests.WithLabelValues(s.provider, s.model, lane, "error").Inc()
		ametrics.ItemsFailed.WithLabelValues(g.route, "error").Add(float64(len(g.items)))
		ctx := context.WithoutCancel(ctx) // the items go back, also as the process ends
		if errors.Is(err, context.Canceled) {
			// Shutting down: close the request (its estimate must not count
			// against the budget) and return the items without an attempt.
			return p.Store.AbortRequests(ctx, []uuid.UUID{s.id}, "cancelled", 0)
		}
		if errors.Is(err, provider.ErrNoCredit) {
			return p.Store.AbortRequests(ctx, []uuid.UUID{s.id}, err.Error(), registry.CreditRetry)
		}
		if errors.Is(err, provider.ErrUnavailable) || errors.Is(err, registry.ErrUnavailable) {
			// Nobody was there to read it: that costs the items no try.
			return p.Store.AbortRequests(ctx, []uuid.UUID{s.id}, err.Error(), unavailableWait)
		}
		return p.Store.FailRequest(ctx, s.id, err.Error(), p.Cfg.Limits.MaxAttempts)
	}
	ametrics.Requests.WithLabelValues(s.provider, s.model, lane, "ok").Inc()
	ametrics.RequestSecs.WithLabelValues(s.provider, s.model).Observe(p.now().Sub(start).Seconds())
	return p.handle(ctx, s, b.items, b.hashes, resp)
}

// QueueMetrics refreshes the queue gauges.
func (p *Pipeline) QueueMetrics(ctx context.Context) error {
	stats, err := p.Store.Stats(ctx)
	if err != nil {
		return err
	}
	ametrics.QueueDepth.Reset()
	ametrics.QueueAge.Reset()
	for _, q := range stats {
		ametrics.QueueDepth.WithLabelValues(q.Lane, q.Route).Set(float64(q.Depth))
		ametrics.QueueAge.WithLabelValues(q.Lane, q.Route).Set(q.OldestAge.Seconds())
	}
	n, err := p.Store.DeadLetterCount(ctx)
	if err != nil {
		return err
	}
	ametrics.DeadLetters.Set(float64(n))
	return nil
}

// RecordModels writes a series break for every route whose model, prompt
// or taxonomy changed since the last run.
func (p *Pipeline) RecordModels(ctx context.Context) error {
	names := make([]string, 0, len(p.Cfg.Routes))
	for n := range p.Cfg.Routes {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		r := p.Cfg.Routes[n]
		if !r.On() {
			continue
		}
		form := p.Form()
		if n == core.RoutePost && p.Cfg.MediaContext.CommentsSpeech > 0 {
			form.CommentMedia = false // only the comments are asked about otherwise
		}
		version := form.PromptVersion()
		if n == core.RouteImage || n == core.RouteVideo {
			version = p.MediaParts().PromptVersion()
		}
		changed, err := p.Store.RecordModelChange(ctx, n, r.Model, version, p.Taxonomy().Version)
		if err != nil {
			return err
		}
		if changed {
			slog.Info("analysis: route configuration recorded", "route", n, "model", r.Model, "prompt", version,
				"taxonomy", p.Taxonomy().Version)
		}
	}
	return nil
}

// routeOrder lists the text routes the lanes serve, most urgent first.
var routeOrder = []string{core.RouteComment, core.RoutePost, core.RouteEscalation, core.RouteAudit}
