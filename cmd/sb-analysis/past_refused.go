package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// pastRefusedCmd shows our team the entities of the past that stay out
// because a name of theirs was refused since, and brings back those a person
// accepts. The names are for a person's eyes: they are printed to a terminal
// only, never into a job's log or a file.
func pastRefusedCmd(args []string) error {
	fs := flag.NewFlagSet("past-readings refused", flag.ExitOnError)
	show := fs.Bool("show-names", false, "list them, with their names, to a terminal")
	accept := fs.String("accept", "", "bring these back (entity IDs, by commas): a person's decision, which the curation leaves alone")
	open := openStore(fs, args)
	if *show == (*accept != "") {
		return errors.New("want one of --show-names and --accept")
	}
	if *show && !terminal(os.Stdout) {
		return errors.New("--show-names prints names of people: only to a terminal (kubectl exec -it)")
	}
	st, closeDB, err := open()
	if err != nil {
		return err
	}
	defer closeDB()
	if *show {
		return printPastRefused(context.Background(), os.Stdout, st)
	}
	return acceptPast(context.Background(), os.Stdout, st, strings.Split(*accept, ","))
}

func isRefused(s entities.PastStep) bool {
	return s.Fate == entities.PastRefused || s.Fate == entities.PastUndone
}

func printPastRefused(ctx context.Context, w io.Writer, st *store.Store) error {
	plan, err := planPast(ctx, st, nil)
	if err != nil {
		return err
	}
	refusals, err := st.Refusals(ctx)
	if err != nil {
		return err
	}
	o := &ew{w: w}
	for _, part := range []struct {
		title  string
		people bool
	}{{"People", true}, {"The rest", false}} {
		n := 0
		for _, s := range plan.steps {
			if isRefused(s) && (s.Past.Type == "person_public") == part.people {
				n++
			}
		}
		o.printf("%s: %d refused since, the most often named first\n", part.title, n)
		// The plan has the most often named first already.
		for i, s := range plan.steps {
			if !isRefused(s) || (s.Past.Type == "person_public") != part.people {
				continue
			}
			o.printf("\n  %s (%s)\n", strings.Join(s.Past.Names(), " / "), s.Past.Type)
			o.printf("    named %d times in the past readings, %d times since\n", s.Past.Mentions, plan.named[i])
			for _, name := range s.RefusedAs {
				r := refusals[[2]string{textnorm.Normalize(name), s.Past.Type}]
				by := "the curation (" + r.By + ")"
				switch r.By {
				case "owner":
					by = "a person"
				case "archive":
					by = "the names step, as another name of it was refused"
				}
				o.printf("    refused as \"%s\" by %s, %s\n", name, by, r.At.In(st.Loc).Format("2006-01-02 15:04"))
			}
			if s.Fate == entities.PastUndone {
				o.printf("    on today's list by mistake, until past-readings names --apply\n")
			}
			o.printf("    sb-analysis past-readings refused --accept %s\n", s.Past.ID)
		}
		o.printf("\n")
	}
	return o.err
}

// acceptPast brings refused entities back, by a person's decision: with
// their ID of then, and what names them since linked. It prints no ID.
func acceptPast(ctx context.Context, w io.Writer, st *store.Store, ids []string) error {
	want := map[string]bool{}
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" {
			want[id] = true
		}
	}
	plan, err := planPast(ctx, st, func(id string) bool { return want[id] })
	if err != nil {
		return err
	}
	steps := slices.DeleteFunc(plan.steps, func(s entities.PastStep) bool { return !s.Accepted || s.Fate == entities.PastPrivate })
	if len(want) == 0 || len(steps) != len(want) {
		return fmt.Errorf("%d of the %d IDs are of refused entities (past-readings refused --show-names lists them): nothing changed", len(steps), len(want))
	}
	linked, err := st.RestoreEntities(ctx, steps)
	if err != nil {
		return err
	}
	o := &ew{w: w}
	o.printf("done: %d accepted; %d names in this database's own readings got an ID\n", len(steps), linked)
	return o.err
}
