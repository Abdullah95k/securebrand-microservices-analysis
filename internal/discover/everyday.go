package discover

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// The comparison that finds everyday words (analysis.keywords.discover.
// everyday): how often a term stands in the posts of accounts tied to Iraq
// against those of accounts from abroad. The lift can't tell: it compares a
// group's items with all our items, and those are mostly Iraqi, so a word of
// ordinary news Arabic looks special to a group.

const (
	// awayPosts: an account from abroad says something from this many posts
	// on; awayOwn: and is from abroad only while fewer than 1 in this many of
	// them name one of the owner's own keywords.
	awayPosts = 20
	awayOwn   = 10
	// minAway: with fewer posts from abroad in a term's script, nothing is
	// judged.
	minAway = 1000
	// backAt: a word once found everyday counts again only when it is this
	// many times the line's (so it doesn't go back and forth at the line).
	backAt = 1.5
	// maxCompared bounds the posts read on each side.
	maxCompared = 300_000
)

// The scripts a term is compared in: an English everyday word would look
// Iraqi, or foreign, only because of who writes English.
const (
	arabicPosts = iota
	latinPosts
	allPosts
	scripts
)

// Compared is how often a term stands on each side.
type Compared struct {
	Home, Away, AwayAccounts int
	// Times: how many times as frequent at accounts tied to Iraq.
	Times float64
	// Enough: there were posts enough from abroad to judge it.
	Enough bool
}

// Compare counts terms over the posts of both sides.
type Compare struct {
	terms  map[string]int32 // the words of a term -> its number
	script []int            // by number
	first  map[string]int   // a term's first word -> the most words of a term that begins with it
	own    *Matcher

	home      []int
	homePosts [scripts]int
	away      map[string]*awayAccount
}

// awayAccount is one account that may be from abroad; its posts that name
// one of the owner's keywords are only counted as such: there a term would
// not stand alone.
type awayAccount struct {
	posts, own int
	counted    [scripts]int
	hits       map[int32]int
}

// PlainKey is the words of a term as the collectors look for them: without
// a hashtag's sign and underscores.
func PlainKey(s string) string { return textnorm.Normalize(s) }

// NewCompare builds the count of terms (any spelling; the same words count
// once). own matches the owner's listed keywords alone, without variants:
// those are compared themselves.
func NewCompare(terms []string, own *Matcher) *Compare {
	c := &Compare{terms: map[string]int32{}, first: map[string]int{}, own: own, away: map[string]*awayAccount{}}
	for _, t := range terms {
		k := PlainKey(t)
		if _, ok := c.terms[k]; ok || k == "" {
			continue
		}
		c.terms[k] = int32(len(c.script)) // #nosec G115 -- far fewer terms
		words := strings.Fields(k)
		c.first[words[0]] = max(c.first[words[0]], len(words))
		script := allPosts
		switch textnorm.Script(k) {
		case "arabic":
			script = arabicPosts
		case "latin":
			script = latinPosts
		}
		c.script = append(c.script, script)
	}
	c.home = make([]int, len(c.script))
	return c
}

// Add counts one post of an account tied to Iraq, or from abroad.
func (c *Compare) Add(text string, hashtags []string, source string, away bool) {
	text = textnorm.StripLinks(text + " " + strings.Join(hashtags, " "))
	var a *awayAccount
	if away {
		if a = c.away[source]; a == nil {
			a = &awayAccount{hits: map[int32]int{}}
			c.away[source] = a
		}
		a.posts++
		if c.own != nil && len(c.own.Match(text, nil)) > 0 {
			a.own++
			return
		}
	}
	var in [scripts]bool
	in[allPosts] = true
	switch textnorm.Script(text) {
	case "arabic":
		in[arabicPosts] = true
	case "latin":
		in[latinPosts] = true
	case "mixed":
		in[arabicPosts], in[latinPosts] = true, true
	}
	for s, ok := range in {
		switch {
		case !ok:
		case away:
			a.counted[s]++
		default:
			c.homePosts[s]++
		}
	}
	for _, n := range c.find(textnorm.Tokens(textnorm.Normalize(text))) {
		switch {
		case !in[c.script[n]]:
		case away:
			a.hits[n]++
		default:
			c.home[n]++
		}
	}
}

// find returns the terms that stand in words, each once.
func (c *Compare) find(words []string) []int32 {
	var out []int32
	for i, w := range words {
		for n := 1; n <= c.first[w] && i+n <= len(words); n++ {
			t, ok := c.terms[strings.Join(words[i:i+n], " ")]
			if !ok {
				continue
			}
			seen := false
			for _, x := range out {
				seen = seen || x == t
			}
			if !seen {
				out = append(out, t)
			}
		}
	}
	return out
}

// Result gives each term's count, by its words (PlainKey), and how many
// accounts and posts from abroad it rests on.
func (c *Compare) Result() (by map[string]Compared, accounts, posts int) {
	away, from := make([]int, len(c.script)), make([]int, len(c.script))
	var total [scripts]int
	for _, a := range c.away {
		if a.posts < awayPosts || a.own*awayOwn >= a.posts {
			continue
		}
		accounts++
		for s, n := range a.counted {
			total[s] += n
		}
		for t, n := range a.hits {
			away[t] += n
			from[t]++
		}
	}
	by = make(map[string]Compared, len(c.terms))
	for k, t := range c.terms {
		s := c.script[t]
		home, abroad := (float64(c.home[t])+0.5)/float64(c.homePosts[s]+1), (float64(away[t])+0.5)/float64(total[s]+1)
		by[k] = Compared{Home: c.home[t], Away: away[t], AwayAccounts: from[t], Times: home / abroad,
			Enough: total[s] >= minAway && c.homePosts[s] >= minAway}
	}
	return by, accounts, total[allPosts]
}

// Everyday reports whether the rule calls a term an everyday word: seen in
// MinPosts posts of MinAccounts accounts from abroad, and less than Times
// times as frequent at accounts tied to Iraq. With fewer posts it stays as
// the model said: it brings next to nothing from abroad. was: the rule's
// answer before, kept until the term is clearly over the line.
func Everyday(x Compared, was bool, c config.AnalysisEveryday) bool {
	if !x.Enough {
		return was
	}
	if was {
		return x.Times < backAt*c.Times
	}
	return x.Away >= c.MinPosts && x.AwayAccounts >= c.MinAccounts && x.Times < c.Times
}

// compare compares the discovered terms and the variants once for each day
// counted, and keeps the answers (counts only). What they change for the
// collectors is the lifecycle's part, with Everyday.Apply.
func (j *Job) compare(ctx context.Context, day time.Time) error {
	c := j.Cfg.Everyday
	if done, err := j.Store.ComparisonDone(ctx, day); err != nil || done {
		return err
	}
	start := time.Now()
	words, err := j.Store.ComparedWords(ctx)
	if err != nil || len(words) == 0 {
		return err
	}
	kws, err := j.Store.DiscoveryKeywords(ctx)
	if err != nil {
		return err
	}
	var listed []Keyword
	for _, k := range kws {
		if !k.Variant {
			listed = append(listed, Keyword{ID: k.ID, Group: k.Group, Spelling: k.Spelling})
		}
	}
	_, to := j.Store.DayBounds(day)
	from := to.AddDate(0, 0, -c.Days)
	sides, err := j.Store.ComparedAccounts(ctx, from, to, awayPosts)
	if err != nil {
		return err
	}
	var all [2]int // home, away
	var accounts [2]int
	for _, a := range sides {
		i := 0
		if a.Away {
			i = 1
		}
		all[i] += a.Posts
		accounts[i]++
	}
	if all[0] < minAway || all[1] < minAway {
		if !j.awayLogged {
			slog.Warn("analysis: search words not compared: too few posts of accounts tied to Iraq, or from abroad",
				"home_accounts", accounts[0], "home_posts", all[0], "away_accounts", accounts[1], "away_posts", all[1])
			j.awayLogged = true
		}
		return nil
	}
	j.awayLogged = false
	spellings := make([]string, len(words))
	for i, w := range words {
		spellings[i] = w.Spelling
	}
	cmp := NewCompare(spellings, NewMatcher(listed, nil, nil))
	homeRead := 0
	share := func(n int) float64 { return min(1, float64(maxCompared)/float64(n)) }
	// Day by day, so no single query runs long.
	for d := from; d.Before(to); d = d.AddDate(0, 0, 1) {
		if err := j.Store.ScanComparedPosts(ctx, d, d.AddDate(0, 0, 1), sides, share(all[0]), share(all[1]),
			func(text string, hashtags []string, source string, away bool) {
				cmp.Add(text, hashtags, source, away)
				if !away {
					homeRead++
				}
			}); err != nil {
			return err
		}
	}
	by, awayAccounts, awayRead := cmp.Result()
	run := store.Comparison{Day: day, HomeAccounts: accounts[0], AwayAccounts: awayAccounts, HomePosts: homeRead, AwayPosts: awayRead}
	for i := range words {
		w := &words[i]
		x := by[PlainKey(w.Spelling)]
		w.Home, w.Away, w.AwayAccounts, w.Times = x.Home, x.Away, x.AwayAccounts, x.Times
		w.Everyday = Everyday(x, w.Everyday, c)
		n, every := &run.Terms, &run.EverydayTerms
		if w.Variant {
			n, every = &run.Variants, &run.EverydayVariants
		}
		*n++
		if w.Everyday {
			*every++
		}
	}
	run.Seconds = time.Since(start).Seconds()
	written, err := j.Store.WriteComparison(ctx, run, words)
	if err != nil || !written {
		return err
	}
	for kind, n := range map[string][2]int{"term": {run.Terms, run.EverydayTerms}, "variant": {run.Variants, run.EverydayVariants}} {
		ametrics.ComparedWords.WithLabelValues(kind, "compared").Set(float64(n[0]))
		ametrics.ComparedWords.WithLabelValues(kind, "everyday").Set(float64(n[1]))
	}
	// Counts only: no word, group or account is logged.
	slog.Info("analysis: search words compared with posts from abroad", "day", day.Format(time.DateOnly),
		"home_accounts", run.HomeAccounts, "home_posts", run.HomePosts, "away_accounts", run.AwayAccounts, "away_posts", run.AwayPosts,
		"terms", run.Terms, "everyday_terms", run.EverydayTerms, "variants", run.Variants, "everyday_variants", run.EverydayVariants,
		"apply", c.Apply, "seconds", int(run.Seconds))
	return nil
}
