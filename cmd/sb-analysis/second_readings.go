package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/adapter"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// How many posts leave the list in one step, and the pause before the next.
const (
	secondReadingsStep  = 1000
	secondReadingsPause = 200 * time.Millisecond
)

// secondReadingsCmd counts the posts that wait and were read already, and takes
// the old ones off the list (the owner's D-234: nothing is judged twice).
func secondReadingsCmd(args []string) error {
	fs := flag.NewFlagSet("second-readings", flag.ExitOnError)
	platform := fs.String("platform", "", `with --apply: whose, by the code the IDs begin with ("yt")`)
	apply := fs.Bool("apply", false, "take them off the list; the posts and their readings stay")
	open := openStore(fs, args)
	if *apply != (*platform != "") {
		return errors.New("--apply and --platform go together; without them everything is only counted")
	}
	if *apply && adapter.PlatformName(*platform) == *platform {
		return errors.New(`--platform: no such code; it is the one the IDs begin with, such as "yt"`)
	}
	st, closeDB, err := open()
	if err != nil {
		return err
	}
	defer closeDB()
	return secondReadings(context.Background(), st, *platform, *apply, os.Stdout)
}

func secondReadings(ctx context.Context, st *store.Store, platform string, apply bool, w io.Writer) error {
	o := &ew{w: w}
	count := func() error {
		all, err := st.SecondReadings(ctx)
		if err != nil {
			return err
		}
		o.printf("%-12s %14s %14s %24s\n", "platform", "posts waiting", "read already", "old, only text changed")
		for _, c := range all {
			o.printf("%-12s %14d %14d %24d\n", adapter.PlatformName(c.Platform), c.Waiting, c.Read, c.Old)
		}
		return o.err
	}
	if err := count(); err != nil {
		return err
	}
	if !apply {
		o.printf("\nnothing was changed. --platform CODE --apply takes a platform's last column off the list; the posts and their readings stay\n")
		return o.err
	}
	n, err := st.DropSecondReadings(ctx, platform, secondReadingsStep, secondReadingsPause)
	o.printf("\n%d posts of %s taken off the list; they and their readings stay\n\n", n, adapter.PlatformName(platform))
	if err != nil {
		return err
	}
	return count()
}
