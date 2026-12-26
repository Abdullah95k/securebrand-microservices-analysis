package main

import (
	"context"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"unicode/utf8"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/adapter"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
)

// topicsCmd reviews and edits the dynamic topic list.
func topicsCmd(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("topics: want find, list, approve, rename, merge, reject, curate, import, compare or rest")
	}
	sub, args := args[0], args[1:]
	if sub == "compare" {
		return topicsCompareCmd(args)
	}
	if sub == "rest" {
		return topicsRestCmd(args)
	}
	fs := flag.NewFlagSet("topics "+sub, flag.ExitOnError)
	status := fs.String("status", "candidate", "list: candidate, active, merged, rejected or all")
	minSeen := fs.Int("min-seen", 0, "list: candidates used by at least this many items")
	id := fs.String("id", "", "approve, rename, reject: topic id")
	en := fs.String("en", "", "approve, rename: English name")
	ar := fs.String("ar", "", "approve, rename: Arabic name")
	parent := fs.String("parent", "", "approve: move under this top-level topic")
	from := fs.String("from", "", "merge: topic merged away")
	into := fs.String("into", "", "merge: topic kept")
	file := fs.String("file", "", "import: taxonomy YAML file (format of configs/analysis/taxonomy.v1.yaml)")
	return withApp("topics", args, fs, func(ctx context.Context, a *app.App) error {
		if !a.Cfg.Analysis.Topics.Dynamic {
			return fmt.Errorf("analysis.topics.dynamic is off: the taxonomy file is the topic list")
		}
		var d store.TopicDecision
		switch sub {
		case "find":
			q := strings.Join(fs.Args(), " ")
			hits, err := a.Store.FindTopics(ctx, q)
			if err != nil {
				return err
			}
			if len(hits) == 0 {
				fmt.Println("no topic matches", q)
				return nil
			}
			ids := make([]string, len(hits))
			w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "ID\tENGLISH\tARABIC\tMATCH")
			for i, h := range hits {
				ids[i] = h.ID
				how := fmt.Sprintf("%.0f%%", 100*h.Score)
				if h.Under != "" {
					how = "sub-topic of " + h.Under
				}
				_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", h.ID, h.EN, h.AR, how)
			}
			if err := w.Flush(); err != nil {
				return err
			}
			n, err := a.Store.TopicItems(ctx, ids)
			if err != nil {
				return err
			}
			fmt.Printf("\n%d analysed items carry one of these topics. In SQL: WHERE topics && ARRAY['%s']\n", n, strings.Join(ids, "','"))
			return nil
		case "list":
			st := *status
			if st == "all" {
				st = ""
			}
			rows, err := a.Store.Topics(ctx, st, *minSeen)
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "ID\tSTATUS\tITEMS\tENGLISH\tARABIC\tMERGED INTO\tLAST USED (Iraq time)")
			for _, r := range rows {
				_, _ = fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\t%s\t%s\n", r.ID, r.Status, r.Seen, r.EN, r.AR, r.MergedInto,
					r.LastSeen.In(a.Store.Loc).Format("2006-01-02 15:04"))
			}
			return w.Flush()
		case "approve", "rename":
			d = store.TopicDecision{ID: *id, Action: sub, EN: *en, AR: *ar, Parent: *parent}
		case "reject":
			d = store.TopicDecision{ID: *id, Action: sub}
		case "merge":
			d = store.TopicDecision{ID: *from, Action: sub, Into: *into}
		case "curate":
			if err := a.RefreshTaxonomy(ctx); err != nil {
				return err
			}
			v, err := a.Curator().Run(ctx)
			if err != nil {
				return err
			}
			if v == "" {
				fmt.Println("no change")
			} else {
				fmt.Println("topic list updated:", v)
			}
			return nil
		case "import":
			tax, err := taxonomy.Load(*file)
			if err != nil {
				return err
			}
			v, err := a.Store.ImportTaxonomy(ctx, tax, "owner")
			if err != nil {
				return err
			}
			fmt.Println("imported, taxonomy version", v)
			return nil
		default:
			return fmt.Errorf("topics: unknown subcommand %q", sub)
		}
		if d.ID == "" {
			return fmt.Errorf("topics %s: --id (or --from) is required", sub)
		}
		v, err := a.Store.ApplyTopicDecisions(ctx, []store.TopicDecision{d}, "owner "+sub)
		if err != nil {
			return err
		}
		fmt.Println("done, taxonomy version", v)
		return nil
	})
}

// authorsCmd reviews bot detection: flagged authors, the owner's decision
// on one, or a scoring run now.
func authorsCmd(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("authors: want list, mark, log or score")
	}
	sub, args := args[0], args[1:]
	fs := flag.NewFlagSet("authors "+sub, flag.ExitOnError)
	all := fs.Bool("all", false, "list: every scored author, not only flagged ones")
	limit := fs.Int("limit", 100, "list: at most this many")
	key := fs.String("key", "", "mark, log: the author, as list prints it: an account ID (tt:account:123) or a hex author key")
	platform := fs.String("platform", "facebook", "mark: platform (taken from an account ID when one is given)")
	as := fs.String("as", "", "mark: bot, human (not a bot) or none (back to the score)")
	by := fs.String("by", "", "mark: who decides (your name), kept in the log")
	note := fs.String("note", "", "mark: why (kept in the log)")
	return withApp("authors", args, fs, func(ctx context.Context, a *app.App) error {
		switch sub {
		case "list":
			rows, err := a.Store.Authors(ctx, !*all, *limit)
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "AUTHOR\tPLATFORM\tBOT\tSCORE\tITEMS\tPER DAY\tREASONS\tOWNER")
			for _, r := range rows {
				_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%d\t%.1f\t%s\t%s\n", authorLabel(r.Key), r.Platform, r.Bot, r.Score,
					r.Items, r.PerDay, strings.Join(r.Reasons, ","), r.Override)
			}
			return w.Flush()
		case "mark":
			k, err := authorKey(*key)
			if err != nil {
				return fmt.Errorf("mark: --key: %w", err)
			}
			if code := accountPlatform(*key); code != "" {
				*platform = adapter.PlatformName(code)
			}
			override := *as
			switch override {
			case "none":
				override = ""
			case "":
				return fmt.Errorf("mark: --as bot, human or none")
			}
			if err := a.Store.OverrideAuthor(ctx, *platform, k, override, *by, *note); err != nil {
				return err
			}
			fmt.Println("done (logged)")
			return nil
		case "log":
			var k []byte
			if *key != "" {
				var err error
				if k, err = authorKey(*key); err != nil {
					return fmt.Errorf("log: --key: %w", err)
				}
			}
			rows, err := a.Store.AuthorOverrides(ctx, k, *limit)
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "WHEN (Iraq time)\tAUTHOR\tDECISION\tBEFORE\tAFTER\tBY\tNOTE")
			for _, o := range rows {
				dec := o.Override
				if dec == "" {
					dec = "back to score"
				}
				_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", o.At.In(a.Store.Loc).Format("2006-01-02 15:04"), authorLabel(o.Key),
					dec, o.Before, o.After, o.By, o.Note)
			}
			return w.Flush()
		case "score":
			run, err := a.ScoreBots(ctx)
			if err != nil {
				return err
			}
			fmt.Printf("scored %d authors, %d flagged, %d changed\n", run.Scored, run.Flagged, run.Changed)
			return nil
		}
		return fmt.Errorf("authors: unknown subcommand %q", sub)
	})
}

// Authors are keyed by the contract's account ID ("tt:account:123") for
// items read from the contract, and by fbs's opaque author key for items
// read from fb.* topics. The commands take and print either.

// authorKey reads an author named on the command line.
func authorKey(s string) ([]byte, error) {
	if accountPlatform(s) != "" {
		return []byte(s), nil
	}
	k, err := hex.DecodeString(s)
	if err != nil || len(k) == 0 {
		return nil, fmt.Errorf("want an account ID (tt:account:123) or a hex author key, as authors list prints it")
	}
	return k, nil
}

// authorLabel prints a stored author key: an account ID as it is, any
// other key in hex.
func authorLabel(k []byte) string {
	if utf8.Valid(k) && accountPlatform(string(k)) != "" {
		return string(k)
	}
	return hex.EncodeToString(k)
}

// accountPlatform is the platform code of a contract account ID
// ("tt:account:123" gives "tt"), or "" for anything else.
func accountPlatform(s string) string {
	p := strings.SplitN(s, ":", 3)
	if len(p) != 3 || p[0] == "" || p[1] != "account" || p[2] == "" {
		return ""
	}
	return p[0]
}
