package main

import (
	"context"
	"flag"
	"io"
	"os"
	"slices"
	"text/tabwriter"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// restShares are the limits the report shows: one text in so many.
var restShares = []int{2_000, 5_000, 10_000, 20_000, 50_000, 100_000}

// topicsRestCmd counts how many topics of the list few texts carry, for
// several limits: what analysis.topics.rest would take off it. It changes
// nothing and names no topic.
func topicsRestCmd(args []string) error {
	fs := flag.NewFlagSet("topics rest", flag.ExitOnError)
	days := fs.Int("days", 0, "count what was read in so many days, for the topics on the list all that time (default: analysis.topics.rest.after)")
	return withApp("topics", args, fs, func(ctx context.Context, a *app.App) error {
		c := a.Cfg.Analysis.Topics.Rest
		if *days > 0 {
			c.After = time.Duration(*days) * 24 * time.Hour
		}
		return topicsRest(ctx, a.Store, c, os.Stdout)
	})
}

func topicsRest(ctx context.Context, st *store.Store, c config.TopicsRest, w io.Writer) error {
	limits := map[float64]string{c.MinShare: "  <- min_share"}
	for _, n := range restShares {
		if share := 1 / float64(n); share != c.MinShare {
			limits[share] = ""
		}
	}
	shares := make([]float64, 0, len(limits))
	for share := range limits {
		shares = append(shares, share)
	}
	slices.Sort(shares)
	u, err := st.TopicsUse(ctx, time.Now().Add(-c.After), shares[len(shares)-1])
	if err != nil {
		return err
	}
	listed, resting, err := st.TopicsListed(ctx)
	if err != nil {
		return err
	}
	o := &ew{w: w}
	o.printf("topics on the list: %d; off it until new texts propose them: %d\n", listed, resting)
	o.printf("%d of those on it may rest: on it for %d days, not from the taxonomy file, not decided on by a person, no sub-topics on the list\n",
		len(u.Topics), int(c.After.Hours()/24))
	o.printf("read in that time: %d texts, pictures and videos\n", u.Read)
	tw := tabwriter.NewWriter(o.w, 0, 4, 2, ' ', tabwriter.AlignRight)
	t := &ew{w: tw, err: o.err}
	t.printf("fewer than one in\tthat is, uses below\ttopics\ttheir uses\t\n")
	for _, share := range shares {
		ids, uses := u.Below(share)
		t.printf("%.0f\t%.0f\t%d\t%d\t%s\n", 1/share, share*float64(u.Read), len(ids), uses, limits[share])
	}
	if o.err = t.err; o.err == nil {
		o.err = tw.Flush()
	}
	o.printf("nothing changed: analysis.topics.rest.apply takes them off once a day (now: %s)\n", map[bool]string{true: "on", false: "off"}[c.Apply])
	return o.err
}
