package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"text/tabwriter"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// The waits and places the report shows.
var (
	storedWaits  = []time.Duration{10 * time.Minute, time.Hour, 6 * time.Hour, 24 * time.Hour}
	storedPlaces = []int{50, 100, 200}
)

// commentsCmd runs "comments stored" (what this database keeps about
// comments, and how much of it is used later) and "comments archived"
// (whether the platform's ClickHouse has the ones set aside). Both are
// read-only and print counts only.
func commentsCmd(args []string) error {
	if len(args) > 0 && args[0] == "archived" {
		return commentsArchivedCmd(args[1:])
	}
	if len(args) == 0 || args[0] != "stored" {
		return errors.New("usage: sb-analysis comments stored [--sample 0.5] | comments archived [--comments 300] [--rows 15000000]")
	}
	fs := flag.NewFlagSet("comments stored", flag.ExitOnError)
	sample := fs.Float64("sample", 0.5, "look at so many in 100 of the tables' pages")
	return withApp("comments", args[1:], fs, func(ctx context.Context, a *app.App) error {
		return commentsStored(ctx, a.Store, *sample, os.Stdout)
	})
}

func commentsStored(ctx context.Context, st *store.Store, sample float64, w io.Writer) error {
	if !(sample > 0 && sample <= 100) {
		return errors.New("--sample is above 0 and at most 100")
	}
	c, err := st.CommentsStored(ctx, sample, storedWaits, storedPlaces)
	if err != nil {
		return err
	}
	in100 := func(n, of int64) string {
		if of == 0 {
			return "-"
		}
		return fmt.Sprintf("%.1f", 100*float64(n)/float64(of))
	}
	o := &ew{w: w}
	table := func(fill func(t *ew)) {
		tw := tabwriter.NewWriter(o.w, 0, 4, 2, ' ', tabwriter.AlignRight)
		t := &ew{w: tw, err: o.err}
		fill(t)
		if o.err = t.err; o.err == nil {
			o.err = tw.Flush()
		}
	}
	o.printf("comments set aside, %g in 100 of the table's pages:\n", sample)
	table(func(t *ew) {
		t.printf("platform\trows\twith a like, in 100\ttext came again after 1h, in 100\tread after all\t")
		for _, d := range storedWaits {
			t.printf("over %s after their text, in 100\t", shortWait(d))
		}
		t.printf("\n")
		for _, h := range c.Held {
			t.printf("%s\t%d\t%s\t%s\t%d\t", h.Platform, h.Rows, in100(h.Liked, h.Rows), in100(h.Again, h.Rows), h.Read)
			for _, n := range h.Late {
				t.printf("%s\t", in100(n, h.Read))
			}
			t.printf("\n")
		}
	})
	o.printf("the ranking, %g in 100 of the table's pages: %d rows, %s in 100 with a like\n", sample, c.Ranks.Rows, in100(c.Ranks.Liked, c.Ranks.Rows))
	for i, n := range c.Ranks.Within {
		o.printf("  with a like and among their post's best %d: %s in 100 of all rows\n", storedPlaces[i], in100(n, c.Ranks.Rows))
	}
	o.printf("the largest tables, with their indexes:\n")
	table(func(t *ew) {
		t.printf("table\trows, about\tGB\tbytes a row\t\n")
		for _, s := range c.Tables {
			perRow := "-"
			if s.Rows > 0 {
				perRow = fmt.Sprint(s.Bytes / s.Rows)
			}
			t.printf("%s\t%d\t%.2f\t%s\t\n", s.Name, s.Rows, float64(s.Bytes)/1e9, perRow)
		}
	})
	o.printf("nothing changed\n")
	return o.err
}

func shortWait(d time.Duration) string {
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	return fmt.Sprintf("%dh", int(d.Hours()))
}
