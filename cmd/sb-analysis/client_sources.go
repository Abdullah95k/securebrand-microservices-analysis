package main

import (
	"context"
	"errors"
	"flag"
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
// the pages listed, those with comments, those our team monitors already,
// comments and posts a day over the last --days whole days from the comment
// network, and the estimated AI cost a day at real-time prices, with each
// route's cost per item over the last --cost-days. Read-only; counts only,
// never a page ID.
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
	slog.Info("analysis: client sources report", "organisations", len(r.Orgs), "pages", r.Total.Pages,
		"with_comments", r.Total.WithComments, "ours", r.Total.Ours, "comments_per_day", app.Round2(r.Total.CommentsPerDay),
		"posts_per_day", app.Round2(r.Total.PostsPerDay), "est_usd_per_day", app.Round2(r.Total.USDPerDay))
	return printClientSources(os.Stdout, r)
}

func printClientSources(w io.Writer, r store.ClientSourcesReport) error {
	o := &ew{w: w}
	o.printf("the portal's organisation sets: comments and posts over %d whole days, %s to %s (days in analysis.timezone, the last excluded)\n",
		r.Days, r.From.Format(time.DateOnly), r.To.Format(time.DateOnly))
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
	tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	t = &ew{w: tw}
	t.printf("organisation\tpages\twith comments\tours\tcomments/day\tposts/day\t$/day\t\n")
	row := func(name string, c store.SourcesCounts) {
		t.printf("%s\t%d\t%d\t%d\t%.1f\t%.1f\t%.2f\t\n", name, c.Pages, c.WithComments, c.Ours,
			c.CommentsPerDay, c.PostsPerDay, c.USDPerDay)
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
	o.printf("ours: pages our team monitors already (sources monitor), counted in the totals all the same\n")
	return o.err
}
