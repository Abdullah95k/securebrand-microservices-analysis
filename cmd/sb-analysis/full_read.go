package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/adapter"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

const fullReadUsage = `usage: sb-analysis full-read add [--replace] < list      one "account <id>" or "post <id>" a line; the IDs as on the topics
       sb-analysis full-read clear                         takes everything out of the set; what was read stays read
       sb-analysis full-read count [--own-pages] [--gone] [--days 30] [--request-usd 0.000185] [--comment-usd 0.000042] [--post-usd 0.000165]`

// fullReadCmd keeps the set of accounts and posts whose comments are all read
// (analysis.comments.full), and counts what reading them costs. It prints
// counts only, never an ID: the set is confidential.
func fullReadCmd(args []string) error {
	if len(args) == 0 {
		return errors.New(fullReadUsage)
	}
	switch args[0] {
	case "add":
		return fullReadAddCmd(args[1:])
	case "clear":
		st, closeDB, err := openStore(flag.NewFlagSet("full-read clear", flag.ExitOnError), args[1:])()
		if err != nil {
			return err
		}
		defer closeDB()
		c, err := st.SetFull(context.Background(), nil, true)
		if err != nil {
			return err
		}
		fmt.Printf("%d entries taken out; the set is empty\n", c.Removed)
		return nil
	case "count":
		return fullReadCountCmd(args[1:])
	}
	return errors.New(fullReadUsage)
}

func fullReadAddCmd(args []string) error {
	fs := flag.NewFlagSet("full-read add", flag.ExitOnError)
	replace := fs.Bool("replace", false, "the list is the whole set: what isn't on it leaves the set")
	open := openStore(fs, args)
	keys, err := readFullKeys(os.Stdin)
	if err != nil {
		return err
	}
	st, closeDB, err := open()
	if err != nil {
		return err
	}
	defer closeDB()
	c, err := st.SetFull(context.Background(), keys, *replace)
	if err != nil {
		return err
	}
	fmt.Printf("%d added, %d in the set already, %d taken out; the set has %d accounts and %d posts\n", c.Added, c.There, c.Removed, c.Accounts, c.Posts)
	return nil
}

// readFullKeys reads the list. A line that isn't right stops everything, before
// anything is stored, and is named by its number alone; so does an empty list,
// which is more likely a query that failed than a wish.
func readFullKeys(r io.Reader) ([]store.FullKey, error) {
	var keys []store.FullKey
	kinds := map[string]string{}
	in := bufio.NewScanner(r)
	for n := 1; in.Scan(); n++ {
		f := strings.Fields(in.Text())
		if len(f) == 0 {
			continue
		}
		if len(f) != 2 || f[0] != store.FullAccount && f[0] != store.FullPost {
			return nil, fmt.Errorf(`line %d isn't "account <id>" or "post <id>"; nothing was stored`, n)
		}
		if code := core.PlatformCode(f[1]); code == "" || adapter.PlatformName(code) == code || strings.HasSuffix(f[1], ":") {
			return nil, fmt.Errorf("line %d: its ID isn't one of the topics' (platform code, kind and number, as fb:post:1); nothing was stored", n)
		}
		if was := kinds[f[1]]; was != "" && was != f[0] {
			return nil, fmt.Errorf("line %d: its ID is on the list as the other kind too; nothing was stored", n)
		}
		if kinds[f[1]] == "" {
			keys = append(keys, store.FullKey{Kind: f[0], Key: f[1]})
		}
		kinds[f[1]] = f[0]
	}
	if err := in.Err(); err != nil {
		return nil, fmt.Errorf("the list can't be read: %w", err)
	}
	if len(keys) == 0 {
		return nil, errors.New("the list is empty; nothing was changed (full-read clear empties the set)")
	}
	return keys, nil
}

// fullPrice is what a batch request of comments, each comment in it and a post
// cost.
type fullPrice struct{ Request, Comment, Post float64 }

func (p fullPrice) of(requests, comments, posts int64) float64 {
	return float64(requests)*p.Request + float64(comments)*p.Comment + float64(posts)*p.Post
}

func fullReadCountCmd(args []string) error {
	fs := flag.NewFlagSet("full-read count", flag.ExitOnError)
	days := fs.Int("days", 0, "what was published in the last this many days (0: analysis.comments.full.days)")
	var price fullPrice
	fs.Float64Var(&price.Request, "request-usd", 0.000185, "what a batch request costs before its comments (measured 29 Dec 2026)")
	fs.Float64Var(&price.Comment, "comment-usd", 0.000042, "what each comment in a batch request adds (measured 29 Dec 2026)")
	fs.Float64Var(&price.Post, "post-usd", 0.000165, "what a post costs in a batch (estimated 29 Dec 2026)")
	own := fs.Bool("own-pages", false, "with the pages the portal's organisations list as their own, as analysis.comments.full.own_pages would")
	gone := fs.Bool("gone", false, "with those that only the platform's ClickHouse has, as analysis.comments.full.fetch would fetch them (reads the days' comments there once)")
	cfg := config.MustLoadFromFlags(fs, args)
	st, closeDB, err := storeOf(cfg)
	if err != nil {
		return err
	}
	defer closeDB()
	st.FullOwn = st.FullOwn || *own
	if *days <= 0 {
		*days = cfg.Analysis.Comments.Full.Days
	}
	ctx := context.Background()
	sources, unknown, err := st.FullSources(ctx)
	if err != nil {
		return err
	}
	since := time.Now().AddDate(0, 0, -*days)
	g := cfg.Analysis.Grouping
	by := map[string]*store.FullCount{}
	drawn, alone := 0, 0
	for _, f := range sources {
		all, n, err := st.CountDrawn(ctx, f)
		if err != nil {
			return err
		}
		drawn, alone = drawn+all, alone+n
		if err := st.CountFull(ctx, f, since, cfg.Analysis.History.After, store.FullPacking{Items: g.MaxItems, Chars: g.MaxChars}, by); err != nil {
			return err
		}
	}
	if err := printFullCount(os.Stdout, by, *days, len(sources), unknown, price); err != nil {
		return err
	}
	if _, err = fmt.Printf("\nread as part of the sample: %d; %d of them under posts of which nothing waits any more: comments.full.resend sends these once more as hot\n"+
		"(only under accounts that the service has looked through; it costs no AI call)\n", drawn, alone); err != nil || !*gone {
		return err
	}
	there, err := countGone(ctx, sources, since)
	if err != nil {
		return err
	}
	return printGone(os.Stdout, there, by, g.MaxItems, price)
}

// countGone counts the comments of the set that ClickHouse has, by platform.
func countGone(ctx context.Context, sources []store.FullSource, since time.Time) (map[string]archive.SetCount, error) {
	c, err := archive.ConfigFromEnv(os.Getenv)
	if err != nil {
		return nil, err
	}
	c.Limits = archive.LiveLimits
	db, err := archive.Open(ctx, c, "sb-analysis-report")
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	if err := db.CheckSet(ctx); err != nil {
		return nil, err
	}
	keys := map[string][]string{}
	for _, f := range sources {
		for _, k := range f.Keys() {
			code := core.PlatformCode(k)
			keys[code] = append(keys[code], core.AccountForms(k)...)
		}
	}
	out := map[string]archive.SetCount{}
	w := archive.Window{From: since, Until: time.Now().AddDate(0, 0, 1)}
	for code, ks := range keys {
		n, err := db.CountSet(ctx, w, code, ks, nil)
		if err != nil {
			return nil, err
		}
		out[adapter.PlatformName(code)] = n
	}
	return out, nil
}

// printGone prints how many comments only ClickHouse has, and what reading them
// costs at most: each of their posts can need a request of its own.
func printGone(w io.Writer, there map[string]archive.SetCount, here map[string]*store.FullCount, perRequest int, price fullPrice) error {
	o := &ew{w: w}
	o.printf("\nonly in ClickHouse, which comments.full.fetch fetches once from comments.full.line:\n")
	var n, requests int64
	for _, p := range slices.Sorted(maps.Keys(there)) {
		c, k := there[p], int64(0)
		if h := here[p]; h != nil {
			k = h.Read + h.Queued + h.Aside + h.Behind
		}
		left := max(c.Comments-k, 0)
		r := min(left, max(c.Posts, (left+int64(perRequest)-1)/int64(max(perRequest, 1))))
		o.printf("%s: %d there, %d here: %d to fetch, $%.2f at most\n", p, c.Comments, k, left, price.of(r, left, 0))
		n, requests = n+left, requests+r
	}
	o.printf("all: %d to fetch, $%.2f at most\n(those that were read and have left the database since are among them; they aren't read again)\n", n, price.of(requests, n, 0))
	return o.err
}

// printFullCount prints the count by platform and in all.
func printFullCount(w io.Writer, by map[string]*store.FullCount, days, accounts, unknown int, price fullPrice) error {
	o := &ew{w: w}
	o.printf("comments of the set published in the last %d days, under %d accounts (%d posts of the set aren't here yet)\n", days, accounts, unknown)
	o.printf("queued: to be read anyway; aside: set aside unread; behind: far back in the queue; requests: at least so many\n\n")
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	t := &ew{w: tw}
	t.printf("platform\tread\tqueued\taside\tbehind\ton posts\trequests\told posts\t$ once\tnew a day\trequests a day\t$ a day\t\n")
	line := func(name string, c store.FullCount) {
		t.printf("%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%.2f\t%d\t%d\t%.2f\t\n", name, c.Read, c.Queued, c.Aside, c.Behind, c.Posts, c.Requests, c.OldPosts,
			price.of(c.Requests, c.Aside+c.Behind, c.OldPosts), c.Day, c.DayRequests, price.of(c.DayRequests, c.Day, 0))
	}
	var all store.FullCount
	for _, p := range slices.Sorted(maps.Keys(by)) {
		line(p, *by[p])
		all.Add(*by[p])
	}
	line("all", all)
	if t.err != nil {
		return t.err
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	o.printf("\n$ once: aside, behind and old posts, from comments.full.line. A day: the new comments of the last 24 hours that were set aside, from the day's budget\n")
	o.printf("at batch prices: $%.6f a request, $%.6f a comment in it, $%.6f a post\n", price.Request, price.Comment, price.Post)
	return o.err
}
