package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// entityBrandsCmd lists the brands the portal follows
// (portal.tracked_brands.v1) by reference and state. Their names, and the
// entities one under review could be, are for a person's eyes: --show prints
// them to a terminal only, never into a job's log or a file. Read-only.
func entityBrandsCmd(args []string) error {
	fs := flag.NewFlagSet("entities brands", flag.ExitOnError)
	state := fs.String("state", "", "only those linked, under_review or refused")
	show := fs.Bool("show", false, "print their names, and what one under review could be, to a terminal")
	open := openStore(fs, args)
	switch *state {
	case "", store.BrandLinked, store.BrandReview, store.BrandRefused:
	default:
		return errors.New("--state is linked, under_review or refused")
	}
	if *show && !terminal(os.Stdout) {
		return errors.New("--show prints names of clients' brands: only to a terminal (kubectl exec -it)")
	}
	st, closeDB, err := open()
	if err != nil {
		return err
	}
	defer closeDB()
	rows, err := st.Brands(context.Background(), *state, *show)
	if err != nil {
		return err
	}
	return printBrands(os.Stdout, rows, *show, st.Loc)
}

// entityBrandCmd keeps our team's decision about one brand and answers the
// portal again.
func entityBrandCmd(args []string) error {
	fs := flag.NewFlagSet("entities brand", flag.ExitOnError)
	ref := fs.String("ref", "", "the brand's reference, as entities brands prints it")
	var c store.BrandChoice
	fs.StringVar(&c.EntityID, "entity-id", "", "it is this entity")
	fs.BoolVar(&c.New, "new", false, "it is none of those: make a new entity")
	fs.BoolVar(&c.Refuse, "refuse", false, "it is no brand, but a person or a place")
	open := openStore(fs, args)
	n := 0
	for _, set := range []bool{c.EntityID != "", c.New, c.Refuse} {
		if set {
			n++
		}
	}
	if *ref == "" || n != 1 {
		return errors.New("want --ref and one of --entity-id, --new and --refuse")
	}
	st, closeDB, err := open()
	if err != nil {
		return err
	}
	defer closeDB()
	state, err := st.DecideBrand(context.Background(), *ref, c)
	if err != nil {
		return err
	}
	fmt.Printf("%s: the portal gets the answer\n", state)
	return nil
}

func terminal(f *os.File) bool {
	i, err := f.Stat()
	return err == nil && i.Mode()&os.ModeCharDevice != 0
}

func printBrands(w io.Writer, rows []store.BrandRow, show bool, loc *time.Location) error {
	o := &ew{w: w}
	if len(rows) == 0 {
		o.printf("no brands\n")
		return o.err
	}
	if !show {
		tw := tabwriter.NewWriter(w, 2, 4, 2, ' ', 0)
		t := &ew{w: tw}
		t.printf("REFERENCE\tSTATE\tREASON\tDECIDED BY\tDECIDED (Iraq time)\tOTHER SPELLINGS\n")
		for _, r := range rows {
			t.printf("%s\t%s\t%s\t%s\t%s\t%d\n", r.Ref, r.State, orDash(r.Reason), r.By, r.DecidedAt.In(loc).Format("2006-01-02 15:04"), len(r.Brand.Spellings))
		}
		if t.err != nil {
			return t.err
		}
		return tw.Flush()
	}
	for _, r := range rows {
		o.printf("%s  %s %s, decided by %s, %s\n", r.Ref, r.State, r.Reason, r.By, r.DecidedAt.In(loc).Format("2006-01-02 15:04"))
		o.printf("  %s: %s / %s\n", orDash(r.Brand.Type), orDash(r.Brand.Name), orDash(r.Brand.NameEN))
		if len(r.Brand.Spellings) > 0 {
			o.printf("  also: %s\n", strings.Join(r.Brand.Spellings, ", "))
		}
		if r.EntityID != "" {
			o.printf("  entity: %s\n", r.EntityID)
		}
		for _, f := range r.Fits {
			o.printf("  could be %s (%s, %s): has its %s\n", f.EntityID, f.Name, f.Type, f.How)
		}
		if r.State == store.BrandReview && len(r.Fits) == 0 {
			o.printf("  an entity already has the ID its name would get\n")
		}
	}
	return o.err
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
