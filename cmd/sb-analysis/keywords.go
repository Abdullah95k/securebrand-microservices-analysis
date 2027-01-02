package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/discover"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

const keywordsUsage = `usage: sb-analysis keywords discovered [--days n]
       sb-analysis keywords everyday [--days n]
       sb-analysis keywords pin --group G --language L [--by who] [--note why] TERM
       sb-analysis keywords block [--group G] --language L [--by who] [--note why] TERM
       sb-analysis keywords unpin --group G [--by who] TERM
       sb-analysis keywords unblock [--group G] [--by who] TERM`

// keywordsCmd: the keyword list that grows (REQ-027). "discovered" shows
// the days counted and the discovered terms per group and state (counts
// only: no term and no keyword of the owner's list is printed;
// read-only). "everyday" shows what the comparison with posts from abroad
// found (counts only, read-only). "pin", "block", "unpin" and "unblock" add or lift a
// person's override, which always wins over the model.
func keywordsCmd(args []string) error {
	if len(args) == 0 {
		return errors.New(keywordsUsage)
	}
	switch args[0] {
	case "discovered":
	case "everyday":
		return everydayCmd(args[1:])
	case "pin", "block", "unpin", "unblock":
		return overrideCmd(args[0], args[1:])
	default:
		return errors.New(keywordsUsage)
	}
	fs := flag.NewFlagSet("keywords discovered", flag.ExitOnError)
	days := fs.Int("days", 8, "the last n days counted")
	return withApp("keywords", args[1:], fs, func(ctx context.Context, a *app.App) error {
		list, err := a.Store.DiscoveryDays(ctx, *days)
		if err != nil {
			return err
		}
		counts, err := a.Store.DiscoveredCounts(ctx)
		if err != nil {
			return err
		}
		return printDiscovered(os.Stdout, list, counts, a.Store.Loc)
	})
}

// printDiscovered writes the days counted, newest first, then one line per
// group with its terms by state.
func printDiscovered(w io.Writer, days []store.CountedDay, counts []store.DiscoveredCount, loc *time.Location) error {
	if len(days) == 0 {
		if _, err := fmt.Fprintln(w, "no day counted yet (analysis.keywords.discover.enabled, and the owner's list)"); err != nil {
			return err
		}
	}
	for _, d := range days {
		if _, err := fmt.Fprintf(w, "%s  items %d, matched %d, groups %d, terms kept %d  (counted %s in %.0fs)\n",
			d.Day.Format(time.DateOnly), d.Items, d.Matched, d.Groups, d.Terms, d.CountedAt.In(loc).Format("2006-01-02 15:04"), d.Seconds); err != nil {
			return err
		}
	}
	if len(counts) == 0 {
		_, err := fmt.Fprintln(w, "no discovered term yet")
		return err
	}
	var group string
	var line string
	flush := func() error {
		if group == "" {
			return nil
		}
		_, err := fmt.Fprintln(w, group+":"+line)
		return err
	}
	for _, c := range counts {
		if c.Group != group {
			if err := flush(); err != nil {
				return err
			}
			group, line = c.Group, ""
		}
		line += fmt.Sprintf(" %s %d", c.State, c.N)
	}
	return flush()
}

// everydayCmd shows the last comparisons and how the words stand.
func everydayCmd(args []string) error {
	fs := flag.NewFlagSet("keywords everyday", flag.ExitOnError)
	days := fs.Int("days", 3, "the last n comparisons")
	return withApp("keywords", args, fs, func(ctx context.Context, a *app.App) error {
		list, err := a.Store.Comparisons(ctx, *days)
		if err != nil {
			return err
		}
		c := a.Cfg.Analysis.Keywords.Discover.Everyday
		counts, err := a.Store.ComparedCounts(ctx, c.MinPosts, c.MinAccounts)
		if err != nil {
			return err
		}
		return printEveryday(os.Stdout, list, counts, a.Store.Loc)
	})
}

// printEveryday writes the comparisons, newest first, then one line per kind
// of word. Counts only.
func printEveryday(w io.Writer, days []store.Comparison, counts []store.ComparedCount, loc *time.Location) error {
	var b strings.Builder
	if len(days) == 0 {
		b.WriteString("nothing compared yet (analysis.keywords.discover.everyday.enabled; once a day after the count)\n")
	}
	for _, d := range days {
		fmt.Fprintf(&b, "%s  tied to Iraq: accounts %d, posts %d; from abroad: accounts %d, posts %d; terms %d, everyday %d; variants %d, everyday %d  (%s in %.0fs)\n",
			d.Day.Format(time.DateOnly), d.HomeAccounts, d.HomePosts, d.AwayAccounts, d.AwayPosts, d.Terms, d.EverydayTerms,
			d.Variants, d.EverydayVariants, d.ComparedAt.In(loc).Format("2006-01-02 15:04"), d.Seconds)
	}
	for i, c := range counts {
		if i == 0 {
			b.WriteString("times as frequent at accounts tied to Iraq as at those from abroad (few: seen too seldom abroad to judge):\n")
		}
		fmt.Fprintf(&b, "%s: %d, compared %d: few %d, under 1 %d, 1-2 %d, 2-3 %d, 3-5 %d, 5-10 %d, 10+ %d; everyday %d, sent as such %d\n", c.Kind, c.Words, c.Compared,
			c.TooFew, c.Bands[0], c.Bands[1], c.Bands[2], c.Bands[3], c.Bands[4], c.Bands[5], c.Everyday, c.Out)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// overrideCmd pins, blocks, unpins or unblocks a term (a hashtag with its
// #, or a phrase), then applies the lifecycle at once (else at the job's
// next pass). A pinned term is always active, outside the caps; a blocked
// one never (blocking a pinned term lifts the pin). A block without
// --group applies to every group. Lifted overrides stay, with who lifted
// them and when.
func overrideCmd(action string, args []string) error {
	fs := flag.NewFlagSet("keywords "+action, flag.ExitOnError)
	group := fs.String("group", "", "the keyword group (required to pin or unpin; a block without it applies to every group)")
	lang := fs.String("language", "", "the term's language, to pin or block: ar, ar-Latn, ckb, kmr or en")
	by := fs.String("by", os.Getenv("USER"), "who (kept with the override)")
	note := fs.String("note", "", "why (kept with the override)")
	return withApp("keywords", args, fs, func(ctx context.Context, a *app.App) error {
		o, err := override(action, strings.Join(fs.Args(), " "), *group, *lang, *by, *note)
		if err != nil {
			return err
		}
		var lifted, found bool
		switch action {
		case "pin", "block":
			found = true
			lifted, err = a.Store.AddKeywordOverride(ctx, o)
		default:
			found, err = a.Store.LiftKeywordOverride(ctx, o)
		}
		if err != nil {
			return err
		}
		d := a.Cfg.Analysis.Keywords.Discover
		st, err := a.Store.SettleDiscovered(ctx, time.Now(), store.Lifecycle{ExpireAfter: d.ExpireAfter, MaxPerGroup: d.MaxPerGroup,
			MaxActive: d.MaxActive, Publish: d.Publish, Everyday: d.Everyday.Apply})
		if err != nil {
			return err
		}
		return printOverride(os.Stdout, action, o.Group, found, lifted, st)
	})
}

// override checks a pin, block, unpin or unblock (discover.NewOverride);
// the CLI's are by "cli" when no one is named.
func override(action, spelling, group, lang, by, note string) (store.Override, error) {
	if by == "" {
		by = "cli"
	}
	o, err := discover.NewOverride(action, spelling, group, lang, by, note)
	if err != nil {
		return o, fmt.Errorf("keywords %s: %w", action, err)
	}
	return o, nil
}

// printOverride says what changed, without the term.
func printOverride(w io.Writer, action, group string, found, lifted bool, st store.Settled) error {
	scope := "every group"
	if group != "" {
		scope = "group " + group
	}
	msg := action + " (" + scope + "): done"
	switch {
	case !found:
		msg = action + " (" + scope + "): there was no such override; nothing changed"
	case lifted:
		msg += "; the pin it had was lifted"
	}
	if st.Skipped {
		msg += "; it applies at the job's next pass"
	} else {
		msg += fmt.Sprintf("; now %d term(s) activated, %d deactivated, %d blocked; %d record(s) and %d tombstone(s) for the collectors; %d override record(s)",
			st.Activated, st.Deactivated, st.Blocked, st.Published, st.Withdrawn, st.Overrides)
	}
	_, err := fmt.Fprintln(w, msg)
	return err
}
