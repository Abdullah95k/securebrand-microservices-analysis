package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// archiveRun is a report over an even sample of what the platform's
// ClickHouse holds, read with the login of the Secret clickhouse-ro.
type archiveRun struct {
	on           bool
	from, until  string
	sample, rows uint64
}

// archiveFlags adds a report's --archive, --from, --until, --sample and
// --rows.
func archiveFlags(fs *flag.FlagSet, sample, rows uint64) *archiveRun {
	a := &archiveRun{}
	fs.BoolVar(&a.on, "archive", false, "count over an even sample of the platform's ClickHouse (CLICKHOUSE_*, the Secret clickhouse-ro), not over our own database")
	fs.StringVar(&a.from, "from", "", "with --archive: from this day (UTC, 2026-11-01)")
	fs.StringVar(&a.until, "until", "", "with --archive: until this day, not included")
	fs.Uint64Var(&a.sample, "sample", sample, "with --archive: take one in this many")
	fs.Uint64Var(&a.rows, "rows", rows, "with --archive: read at most this many rows there (the login has 18 million an hour)")
	return a
}

func (a *archiveRun) window() (archive.Window, error) {
	from, err := time.Parse(time.DateOnly, a.from)
	if err != nil {
		return archive.Window{}, errors.New("--archive needs --from as 2026-11-01")
	}
	until, err := time.Parse(time.DateOnly, a.until)
	if err != nil || !until.After(from) {
		return archive.Window{}, errors.New("--archive needs --until as 2026-12-01, a day after --from")
	}
	if a.sample < 1 || a.rows < 1 {
		return archive.Window{}, errors.New("--sample and --rows need at least 1")
	}
	return archive.Window{From: from, Until: until}, nil
}

func (a *archiveRun) open(ctx context.Context) (*archive.DB, error) {
	c, err := archive.ConfigFromEnv(os.Getenv)
	if err != nil {
		return nil, err
	}
	return archive.Open(ctx, c, "sb-analysis-report")
}

// trackedNames counts f's names over the archive's comments and prints the
// report.
func (a *archiveRun) trackedNames(ctx context.Context, w io.Writer, r store.NamesReport, f *store.NameFinder, limit int, share float64) error {
	win, err := a.window()
	if err != nil {
		return err
	}
	if r.Set.EventID == "" { // nothing to count: read nothing
		return printTrackedNames(w, r, limit, nil, 0)
	}
	db, err := a.open(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	var c store.NameCounts
	s, err := db.Comments(ctx, win, a.sample, a.rows, func(text string) { f.CountText(&c, text) })
	if err != nil {
		return err
	}
	if s.Comments == 0 {
		_, err := fmt.Fprintf(w, "the platform's archive has no comment from %s until %s\n", a.from, a.until)
		return err
	}
	t := &countedTexts{row: "the sample", share: share, days: s.Days, aDay: float64(s.Of) / float64(s.Comments) / float64(max(s.Days, 1)),
		of: fmt.Sprintf("%d comments of the platform's archive, an even sample of the about %d collected from %s until %s (%d rows read there)",
			s.Comments, s.Of, a.from, a.until, s.Rows)}
	return printTrackedNames(w, r.WithTexts(c), limit, t, 0)
}

// entityNames counts the archive's names without an entity ID and prints
// them.
func (a *archiveRun) entityNames(ctx context.Context, w io.Writer) error {
	win, err := a.window()
	if err != nil {
		return err
	}
	db, err := a.open(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	rows := store.NewUnlinkedNames()
	at := map[string]*store.UnlinkedNames{}
	for i := range rows {
		at[rows[i].Type] = &rows[i]
	}
	s, err := db.Names(ctx, win, store.UnlinkedNameTypes, a.sample, a.rows, func(n archive.Name) { at[n.Type].Add(n.Name, n.Text, n.Page, n.Post) })
	if err != nil {
		return err
	}
	o := &ew{w: w}
	o.printf("the platform's archive, %s until %s: an even sample of %d readings, about one in %d (%d rows read there)\n",
		a.from, a.until, s.Readings, a.sample, s.Rows)
	if s.NoText > 0 {
		o.printf("left out: %d names whose item has no text there\n", s.NoText)
	}
	if o.err != nil {
		return o.err
	}
	return printEntityNames(w, rows, "them", 0)
}
