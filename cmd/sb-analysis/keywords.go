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

	contracts "github.com/abdullah95k/securebrand-contracts"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/discover"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/keywords"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

const keywordsUsage = `usage: sb-analysis keywords discovered [--days n]
       sb-analysis keywords pin --group G --language L [--by who] [--note why] TERM
       sb-analysis keywords block [--group G] --language L [--by who] [--note why] TERM
       sb-analysis keywords unpin --group G [--by who] TERM
       sb-analysis keywords unblock [--group G] [--by who] TERM`

// keywordsCmd: the keyword list that grows (REQ-027). "discovered" shows
// the days counted and the discovered terms per group and state (counts
// only: no term and no keyword of the owner's list is printed;
// read-only). "pin", "block", "unpin" and "unblock" add or lift a
// person's override, which always wins over the model.
func keywordsCmd(args []string) error {
	if len(args) == 0 {
		return errors.New(keywordsUsage)
	}
	switch args[0] {
	case "discovered":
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
			MaxActive: d.MaxActive, Publish: d.Publish})
		if err != nil {
			return err
		}
		return printOverride(os.Stdout, action, o.Group, found, lifted, st)
	})
}

// override checks a pin, block, unpin or unblock and gives the term its
// key and kind; to pin or block, its language (kept with the override and
// published on analysis.keyword_overrides.v1) and script; to pin, its
// keyword ID.
func override(action, spelling, group, lang, by, note string) (store.Override, error) {
	spelling = strings.Join(strings.Fields(spelling), " ")
	o := store.Override{Group: group, Spelling: spelling, By: by, Note: note, Action: strings.TrimPrefix(action, "un")}
	if o.By == "" {
		o.By = "cli"
	}
	if strings.HasPrefix(spelling, "#") {
		o.Kind, o.Term = discover.KindHashtag, discover.HashtagKey(spelling)
	} else {
		o.Kind, o.Term = discover.KindPhrase, discover.PhraseKey(spelling)
	}
	if o.Term == "" {
		return o, errors.New("keywords " + action + ": a term is required (a hashtag with its #, or a phrase)")
	}
	if group != "" && contracts.KeywordGroup(group) != group {
		return o, fmt.Errorf("keywords %s: --group must be a group of the list as it is written there (%s)", action, contracts.KeywordGroup(group))
	}
	if o.Action == "pin" && group == "" {
		return o, errors.New("keywords " + action + ": --group is required")
	}
	if action != "pin" && action != "block" {
		return o, nil
	}
	o.Language, o.Script = keywords.Language(lang), prompt.Script(spelling)
	switch {
	case o.Language == "ar" && o.Script == "latin":
		o.Language = "ar-Latn"
	case o.Language == "ar-Latn" && o.Script == "arabic":
		o.Language = "ar"
	}
	switch o.Language {
	case "ar", "ar-Latn", "ckb", "kmr", "en":
	default:
		return o, errors.New("keywords " + action + ": --language must be ar, ar-Latn, ckb, kmr or en")
	}
	if action == "block" {
		return o, nil
	}
	if o.KeywordID = contracts.KeywordID(group, o.Language, spelling); !contracts.ValidKeywordID(o.KeywordID) {
		return o, errors.New("keywords pin: the term gives no valid keyword ID")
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
