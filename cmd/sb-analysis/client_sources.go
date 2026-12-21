package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"text/tabwriter"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

const clientSourcesUsage = `usage: sb-analysis client-sources report [--days 30] [--cost-days 7]`

// clientSourcesCmd reports on the portal's organisation sets (D-102).
func clientSourcesCmd(args []string) error {
	if len(args) == 0 || args[0] != "report" {
		return errors.New(clientSourcesUsage)
	}
	return clientSourcesReportCmd(args[1:])
}

// clientSourcesReportCmd prints, per organisation (by its ID) and in total,
// the pages listed, those with nothing in our data yet, those with
// comments, those our team monitors already, comments a day (over the whole
// days of the last --days the comment network covers) and posts a day, and
// the estimated AI cost a day at real-time prices, with each route's cost
// per item over the last --cost-days. Read-only; counts only, never a page
// ID.
func clientSourcesReportCmd(args []string) error {
	fs := flag.NewFlagSet("client-sources report", flag.ExitOnError)
	days := fs.Int("days", app.ClientSourcesDays, "count comments and posts over this many whole days, to the start of today")
	costDays := fs.Int("cost-days", app.ClientSourcesCostDays, "measure each route's cost per item over this many days")
	open := openStore(fs, args)
	st, closeDB, err := open()
	if err != nil {
		return err
	}
	defer closeDB()
	r, err := st.ClientSourcesReport(context.Background(), time.Now(), *days, *costDays)
	if err != nil {
		return err
	}
	slog.Info("analysis: client sources report", app.ClientSourcesLog(r)...)
	return printClientSources(os.Stdout, r)
}

func printClientSources(w io.Writer, r store.ClientSourcesReport) error {
	measured := r.CommentDays > 0
	o := &ew{w: w}
	o.printf("the portal's organisation sets: posts over %d whole days, %s to %s (days in analysis.timezone, the last excluded)\n",
		r.Days, r.From.Format(time.DateOnly), r.To.Format(time.DateOnly))
	if measured {
		o.printf("comments over %d of the %d days, from %s: the whole days the comment network covers\n",
			r.CommentDays, r.Days, r.CommentsFrom.Format(time.DateOnly))
	} else {
		o.printf("comments: not yet measured (the comment network covers no whole day of the window yet, or analysis.audience is off); $/day is posts only\n")
	}
	o.printf("cost per item at real-time prices, measured over %d days (%s to %s):\n", r.CostDays,
		r.MeasureFrom.UTC().Format("2006-01-02 15:04"), r.Measured.UTC().Format("2006-01-02 15:04 UTC"))
	if o.err != nil {
		return o.err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	t := &ew{w: tw}
	t.printf("route\t$/item\tbasis\t\n")
	for _, c := range r.Routes {
		t.printf("%s\t%.6f\t%s\t\n", c.Route, c.USDPerItem, c.Basis)
	}
	if t.err != nil {
		return t.err
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	o.printf("escalated: %.1f%% of comment and post items; a comment ≈ $%.6f, a post ≈ $%.6f\n",
		100*r.Escalated, r.PerComment, r.PerPost)
	if len(r.Orgs) == 0 {
		o.printf("no organisation lists a page\n")
		return o.err
	}
	if o.err != nil {
		return o.err
	}
	usd := "$/day"
	if !measured {
		usd = "$/day (posts only)"
	}
	tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	t = &ew{w: tw}
	t.printf("organisation\tpages\tno collection yet\twith comments\tours\tcomments/day\tposts/day\t%s\t\n", usd)
	row := func(name string, c store.SourcesCounts) {
		with, perDay := "n/a", "n/a"
		if measured {
			with, perDay = fmt.Sprint(c.WithComments), fmt.Sprintf("%.1f", c.CommentsPerDay)
		}
		t.printf("%s\t%d\t%d\t%s\t%d\t%s\t%.1f\t%.2f\t\n", name, c.Pages, c.NotCollected, with, c.Ours,
			perDay, c.PostsPerDay, c.USDPerDay)
	}
	for _, org := range r.Orgs {
		row(org.ClientID, org.SourcesCounts)
	}
	row("total (a page once)", r.Total)
	if t.err != nil {
		return t.err
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	o.printf("no collection yet: pages with nothing in our data (no item stored, no comment counted): most likely no collector collects them yet, so their 0s say nothing\n")
	o.printf("ours: pages our team monitors already (sources monitor), counted in the totals all the same\n")
	return o.err
}
