package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"text/tabwriter"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/app"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

const trackedNamesUsage = `usage: sb-analysis tracked-names report [--days 7] [--cost-days 7] [--price USD] [--limit 50]
       [--texts FILE|- | --archive --from 2026-11-01 --until 2026-12-01 [--sample 100] [--rows N]]`

// trackedNamesCmd reports on the names the portal's organisations follow
// (portal.tracked_names.v1, D-112): how many comments hold one, how many
// of those nothing else has us read, and what reading them would cost.
// Read-only; counts only: a name is its place in the record's list. With
// --texts the comments are counted from a file or standard input, one a
// line, for figures before anything is collected; with --archive, over an
// even sample of the comments in the platform's ClickHouse.
func trackedNamesCmd(args []string) error {
	if len(args) == 0 || args[0] != "report" {
		return errors.New(trackedNamesUsage)
	}
	fs := flag.NewFlagSet("tracked-names report", flag.ExitOnError)
	days := fs.Int("days", app.TrackedNamesDays, "count over this many whole days, to the start of today")
	costDays := fs.Int("cost-days", app.TrackedNamesCostDays, "measure a comment's cost over this many days")
	price := fs.Float64("price", 0, "what a comment costs to read, in USD, where none was measured (a new server; 0: say so)")
	limit := fs.Int("limit", 50, "print this many names, those in the most comments first (0: all)")
	texts := fs.String("texts", "", "count over the comment texts in this file, one a line (-: standard input), not over the comments stored")
	arc := archiveFlags(fs, 100, 5_000_000)
	open := openStore(fs, args[1:])
	if arc.on && *texts != "" {
		return errors.New("--texts or --archive, not both")
	}
	st, closeDB, err := open()
	if err != nil {
		return err
	}
	defer closeDB()
	ctx := context.Background()
	r, err := st.NamesReport(ctx, time.Now(), *days, *costDays)
	if err != nil {
		return err
	}
	if r.PerComment == 0 && *price > 0 {
		r.PerComment, r.CostDays = *price, 0
	}
	if arc.on {
		f, err := st.LoadNames(ctx)
		if err != nil {
			return err
		}
		return arc.trackedNames(ctx, os.Stdout, r, f, *limit, st.CommentShare)
	}
	if *texts == "" {
		return printTrackedNames(os.Stdout, r, *limit, nil, st.NamesLimit)
	}
	in := io.ReadCloser(os.Stdin)
	if *texts != "-" {
		if in, err = os.Open(*texts); err != nil {
			return err
		}
	}
	defer func() { _ = in.Close() }()
	f, err := st.LoadNames(ctx)
	if err != nil {
		return err
	}
	n, err := f.CountTexts(in)
	if err != nil {
		return err
	}
	return printTrackedNames(os.Stdout, r.WithTexts(n), *limit, &countedTexts{of: "the texts given", row: "the texts given", share: st.CommentShare}, 0)
}

// countedTexts says which texts a report was counted over, when not over
// the comments stored. Of those only the share our own sample reads anyway
// is known.
type countedTexts struct {
	of, row string
	share   float64
	// aDay is how many comments a day stand behind each one counted (0: not
	// known), over days days.
	aDay float64
	days int
}

// printTrackedNames writes the report. texts: it was counted over texts and
// not over the comments stored (nil). daily is the day's limit while reading
// by the names is on (0: off).
func printTrackedNames(w io.Writer, r store.NamesReport, limit int, texts *countedTexts, daily int64) error {
	o := &ew{w: w}
	if r.Set.EventID == "" {
		o.printf("no set of names has come yet (portal.tracked_names.v1, analysis.tracked_names.enabled)\n")
		return o.err
	}
	o.printf("the names the portal's organisations follow: record %s, sent %s: %d names (before: %d; gone: %d)\n",
		r.Set.EventID, r.Set.SentAt.UTC().Format("2006-01-02 15:04 UTC"), r.Set.Names, r.Set.Before, r.Set.Lost)
	switch {
	case r.PerComment > 0 && r.CostDays == 0:
		o.printf("a comment is taken to cost $%.6f (--price): none was measured\n", r.PerComment)
	case r.PerComment > 0:
		o.printf("a comment cost $%.6f to read over the last %d days, escalation's share included\n", r.PerComment, r.CostDays)
	default:
		o.printf("what a comment costs is not measured: no priced request in the last %d days\n", r.CostDays)
	}
	if texts != nil {
		o.printf("counted over %s; extra: those outside our own sample, which reads %.0f%% of all comments\n", texts.of, 100*texts.share)
	} else if r.Days == 0 {
		o.printf("no whole day counted yet between %s and %s: only the comments stored when the set came\n",
			r.From.Format(time.DateOnly), r.To.Format(time.DateOnly))
	}
	if o.err != nil {
		return o.err
	}
	usd := func(extra float64) string {
		if r.PerComment <= 0 {
			return "n/a"
		}
		return fmt.Sprintf("%.2f", extra*r.PerComment)
	}
	extraOf := func(t store.NameTotals) float64 {
		if texts != nil {
			return float64(t.Named) * (1 - texts.share)
		}
		return float64(t.Extra)
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	t := &ew{w: tw}
	t.printf("\tcomments\twith a name\tshare\textra\t$\t\n")
	row := func(name string, n store.NameTotals, per float64) {
		if n.Comments > 0 {
			t.printf("%s\t%.0f\t%.0f\t%.2f%%\t%.0f\t%s\t\n", name, per*float64(n.Comments), per*float64(n.Named), 100*n.Share(),
				per*extraOf(n), usd(per*extraOf(n)))
		}
	}
	if r.Days > 0 {
		row("a day", r.Total, 1/float64(r.Days))
	}
	if texts != nil {
		row(texts.row, r.Set.Checked, 1)
		if texts.aDay > 0 {
			row("a day, about", r.Set.Checked, texts.aDay)
		}
	} else {
		row("latest stored", r.Set.Checked, 1)
	}
	if r.Set.Checked.Comments > 0 {
		row("of each 100,000", r.Set.Checked, 100_000/float64(r.Set.Checked.Comments))
	}
	if t.err != nil {
		return t.err
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if r.Days > 0 {
		o.printf("a day: over %d whole days between %s and %s\n", r.Days, r.From.Format(time.DateOnly), r.To.Format(time.DateOnly))
	}
	if texts != nil && texts.aDay > 0 {
		o.printf("a day: over the %d days that had comments\n", texts.days)
	}
	if texts == nil {
		o.printf("extra: nothing else had them read when they came; a few climb into their post's top comments later\n")
		printNameReading(o, r, daily, usd)
	}
	lines := append([]store.NameLine(nil), r.Lines...)
	sort.SliceStable(lines, func(i, j int) bool { return lines[i].Counted().Share() > lines[j].Counted().Share() })
	found := sort.Search(len(lines), func(i int) bool { return lines[i].Counted().Named == 0 })
	o.printf("%d of %d names found in a comment, %d of them in more than 1%% of all comments: an everyday word, or a brand much talked about\n",
		found, len(lines), r.Common())
	lines = lines[:found]
	if limit > 0 && len(lines) > limit {
		lines = lines[:limit]
	}
	if len(lines) == 0 || o.err != nil {
		return o.err
	}
	tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	t = &ew{w: tw}
	t.printf("place\tshare\tcounted\twith it\textra\t\n")
	for _, l := range lines {
		n, note := l.Counted(), nameNotes[l.State]
		if texts != nil {
			note = ""
		}
		switch {
		case n.Comments < store.NameMinComments:
			note = "too few comments to tell"
		case l.Common() && note == "":
			note = "over 1%"
		case l.Common():
			note += ", over 1%"
		}
		if note != "" {
			note = "  " + note // left-aligned: outside the columns
		}
		t.printf("%d\t%.3f%%\t%d\t%d\t%.0f\t%s\n", l.Place, 100*n.Share(), n.Comments, n.Named, extraOf(n), note)
	}
	if t.err != nil {
		return t.err
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	o.printf("place: the name's place in the record's list, counted from 0\n")
	return o.err
}

// nameNotes says what a name's state means for its comments.
var nameNotes = map[string]string{
	store.NameNew:      "to be judged",
	store.NameTrial:    "on trial",
	store.NameOver:     "held back",
	store.NamePassed:   "passed",
	store.NameReleased: "released by a person",
	store.NameHeld:     "held back by a person",
}

// printNameReading says what is read by the names, or what the switch would
// add.
func printNameReading(o *ew, r store.NamesReport, daily int64, usd func(float64) string) {
	back := 0
	for _, l := range r.Lines {
		if l.State == store.NameOver || l.State == store.NameHeld {
			back++
		}
	}
	n := r.Reading
	if r.Days > 0 && back > 0 {
		extra := float64(n.Extra) / float64(r.Days)
		o.printf("without the %d names held back: about %.0f extra a day, $ %s (a comment holding two names counts twice)\n", back, extra, usd(extra))
	}
	if daily == 0 {
		o.printf("reading by the names is off (analysis.tracked_names.apply)")
		if n.OneOff > 0 {
			o.printf("; the switch would also read about %d comments held unread over the last 30 days, once: $ %s", n.OneOff, usd(float64(n.OneOff)))
		}
		o.printf("\n")
		return
	}
	o.printf("reading by the names is on: today %d comments as they came and %d from those held, of at most %d; %d held ones wait ($ %s)",
		n.New, n.Held, daily, n.Waiting, usd(float64(n.Waiting)))
	if n.Searching {
		o.printf(", and the search for more goes on")
	}
	o.printf("\n")
}
