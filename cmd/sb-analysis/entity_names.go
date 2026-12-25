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

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// entityNamesCmd counts the names without an entity ID in recent readings
// by where they stand: the portal ties such an entry to a brand by its
// name, so a name the model wrote differently than the text finds none.
// Read-only; counts only, never a name. With --archive the readings are an
// even sample of those in the platform's ClickHouse, for a time our own
// database doesn't hold; that needs no database of ours.
func entityNamesCmd(args []string) error {
	fs := flag.NewFlagSet("entities names", flag.ExitOnError)
	days := fs.Int("days", 7, "readings of items published in the last this many days")
	limit := fs.Int("limit", 50000, "count at most this many names, the newest items first")
	arc := archiveFlags(fs, 20, 12_000_000)
	open := openStore(fs, args)
	if *days < 1 || *limit < 1 {
		return errors.New("--days and --limit need at least 1")
	}
	if arc.on {
		return arc.entityNames(context.Background(), os.Stdout)
	}
	st, closeDB, err := open()
	if err != nil {
		return err
	}
	defer closeDB()
	rows, err := st.UnlinkedNames(context.Background(), time.Now().AddDate(0, 0, -*days), *limit)
	if err != nil {
		return err
	}
	return printEntityNames(os.Stdout, rows, fmt.Sprintf("the readings of items from the last %d days", *days), *limit)
}

// printEntityNames writes the counts. of names the readings they are from;
// limit > 0: the most entries counted.
func printEntityNames(w io.Writer, rows []store.UnlinkedNames, of string, limit int) error {
	all := store.UnlinkedNames{Type: "all"}
	for _, r := range rows {
		all.Entries += r.Entries
		all.InText += r.InText
		all.Page += r.Page
		all.Context += r.Context
		all.Latin += r.Latin
		all.Unusable += r.Unusable
		all.Other += r.Other
	}
	o := &ew{w: w}
	if all.Entries == 0 {
		o.printf("no names without an entity ID in %s\n", of)
		return o.err
	}
	o.printf("names without an entity ID in %s: %d\n", of, all.Entries)
	if limit > 0 && all.Entries >= int64(limit) {
		o.printf("(the newest only: --limit %d)\n", limit)
	}
	tw := tabwriter.NewWriter(w, 2, 4, 2, ' ', 0)
	t := &ew{w: tw}
	t.printf("TYPE\tNAMES\tIN THE TEXT\tTHE PAGE'S\tIN THE POST ABOVE\tLATIN, TEXT ISN'T\tTOO SHORT OR LONG\tWRITTEN DIFFERENTLY\n")
	for _, r := range append(rows, all) {
		of := func(n int64) string {
			if r.Entries == 0 {
				return "-"
			}
			return fmt.Sprintf("%d (%.1f%%)", n, 100*float64(n)/float64(r.Entries))
		}
		t.printf("%s\t%d\t%s\t%s\t%s\t%s\t%s\t%s\n", r.Type, r.Entries, of(r.InText), of(r.Page), of(r.Context), of(r.Latin), of(r.Unusable), of(r.Other))
	}
	if t.err != nil {
		return t.err
	}
	if o.err != nil {
		return o.err
	}
	return tw.Flush()
}
