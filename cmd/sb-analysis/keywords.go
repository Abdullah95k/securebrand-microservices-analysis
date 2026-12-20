package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// keywordsCmd: "discovered" shows the keyword list that grows (REQ-027):
// the days counted and the discovered terms per group and state. Counts
// only: no term and no keyword of the owner's list is printed. Read-only.
func keywordsCmd(args []string) error {
	if len(args) == 0 || args[0] != "discovered" {
		return fmt.Errorf("usage: sb-analysis keywords discovered [--days n]")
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
