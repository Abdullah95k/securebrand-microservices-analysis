package pipeline

import (
	"cmp"
	"slices"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// turns hands out a round's requests so that the day's money is shared
// equally by the platforms: the next request is always one of the platform
// that has had the least of it today (the master, 25 Dec 2026). A platform
// with nothing left to send leaves its part to the others. Before, requests
// went out in the order their items were claimed, so when the money ended
// inside a round it had all gone to the platform waiting longest.
//
// Only requests of the same priority take turns: the comment sample and
// history still go after every live item of every platform, and each
// platform's own requests keep the order they were claimed in. With
// batch.posts_first the new short posts of every platform go before the live
// comments of any.
type turns struct {
	// waiting are the requests not handed out yet, by place in line and
	// platform, each in claim order.
	waiting map[place]map[string][]turn
	// spent is each platform's money today, this round's included.
	spent map[string]float64
}

// place is where a request stands in line: its priority; behind is 1 for live
// comments that let new posts go first (batch.posts_first), 0 otherwise; and
// among old items (history) their order while history.newest_first is on
// (store.Claimed.Old, 0 otherwise).
type place struct{ priority, behind, old int }

func (p place) before(q place) bool {
	if p.priority != q.priority {
		return p.priority < q.priority
	}
	if p.behind != q.behind {
		return p.behind < q.behind
	}
	return p.old < q.old
}

// turn is a request and its place in the claim order.
type turn struct {
	at int
	g  group
}

// newTurns shares groups out by spent, the platforms' spend today on the
// route (by platform code; nil: none). postsFirst puts live comments behind
// new posts.
func newTurns(groups []group, spent map[string]float64, postsFirst bool) *turns {
	t := &turns{waiting: map[place]map[string][]turn{}, spent: map[string]float64{}}
	for code, usd := range spent {
		t.spent[code] = usd
	}
	for i, g := range groups {
		at := place{priority: g.priority, old: g.old}
		if postsFirst && g.priority == core.PriorityNormal && !allPosts(g.items) {
			at.behind = 1
		}
		if t.waiting[at] == nil {
			t.waiting[at] = map[string][]turn{}
		}
		code := g.platform()
		t.waiting[at][code] = append(t.waiting[at][code], turn{i, g})
	}
	return t
}

// next is the request whose turn it is (false: none is left).
func (t *turns) next() (group, bool) {
	var first place
	found := false
	for at := range t.waiting {
		if !found || at.before(first) {
			first, found = at, true
		}
	}
	if !found {
		return group{}, false
	}
	by := t.waiting[first]
	code, chosen := "", false
	for c, ts := range by {
		if !chosen || t.spent[c] < t.spent[code] || t.spent[c] == t.spent[code] && ts[0].at < by[code][0].at {
			code, chosen = c, true
		}
	}
	g := by[code][0].g
	if by[code] = by[code][1:]; len(by[code]) == 0 {
		delete(by, code)
	}
	if len(by) == 0 {
		delete(t.waiting, first)
	}
	return g, true
}

// paid counts what a request handed out is expected to cost.
func (t *turns) paid(g group, usd float64) { t.spent[g.platform()] += usd }

// rest is every request not handed out yet, in claim order.
func (t *turns) rest() []group {
	var left []turn
	for _, by := range t.waiting {
		for _, ts := range by {
			left = append(left, ts...)
		}
	}
	slices.SortFunc(left, func(a, b turn) int { return cmp.Compare(a.at, b.at) })
	out := make([]group, len(left))
	for i, l := range left {
		out[i] = l.g
	}
	return out
}

// platform is the platform code of the request's items. Groups packs by
// thread, page or platform, so they are all of one.
func (g group) platform() string {
	if len(g.items) == 0 {
		return ""
	}
	return core.PlatformCode(g.items[0].ContentID)
}

// byTurns puts keys (threads or pages, whose IDs start with their platform's
// code) in turns by platform, each platform's in the order given, so a limit
// that ends inside the list ends it for every platform alike.
func byTurns(keys []string) []string {
	var codes []string
	by := map[string][]string{}
	for _, k := range keys {
		c := core.PlatformCode(k)
		if by[c] == nil {
			codes = append(codes, c)
		}
		by[c] = append(by[c], k)
	}
	if len(codes) < 2 {
		return keys
	}
	out := make([]string, 0, len(keys))
	for i := 0; len(out) < len(keys); i++ {
		for _, c := range codes {
			if i < len(by[c]) {
				out = append(out, by[c][i])
			}
		}
	}
	return out
}

// groupPriority is the priority a request takes its turn at, its most urgent
// item's, and for one of old items only the first of their places in line.
func groupPriority(g *group, c store.Claimed) {
	if len(g.items) == 0 || c.Priority < g.priority {
		g.priority, g.old = c.Priority, c.Old
	} else if c.Priority == g.priority && c.Old < g.old {
		g.old = c.Old
	}
}
