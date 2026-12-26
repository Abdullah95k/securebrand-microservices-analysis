package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/dialecttrain"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	plog "github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/log"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

const pastReadingsUsage = `usage: sb-analysis past-readings copy --from 2026-11-01 --until 2026-12-01 [--step 30000] [--rows-per-hour 9000000] [--pause 1s]
                           [--leave-out careem,baly] [--dry-run]
       sb-analysis past-readings report
       sb-analysis past-readings names [--apply]
       sb-analysis past-readings refused --show-names | --accept <entity ID>[,<entity ID>]
       sb-analysis past-readings topics [--from 2026-11-01] [--until 2026-12-20] [--min-readings 20] [--daily-usd 18] [--apply]`

// pastReadingsCmd brings the readings the AI made before this database began
// from the platform's ClickHouse into analysis.past_readings, or counts those
// held. Counts only are printed.
func pastReadingsCmd(args []string) error {
	if len(args) == 0 {
		return errors.New(pastReadingsUsage)
	}
	switch args[0] {
	case "copy":
		return pastCopyCmd(args[1:])
	case "report":
		st, done, err := openStore(flag.NewFlagSet("past-readings report", flag.ExitOnError), args[1:])()
		if err != nil {
			return err
		}
		defer done()
		return printPastHeld(context.Background(), os.Stdout, st)
	case "names":
		fs := flag.NewFlagSet("past-readings names", flag.ExitOnError)
		apply := fs.Bool("apply", false, "bring the names back; without it they are only counted")
		st, done, err := openStore(fs, args[1:])()
		if err != nil {
			return err
		}
		defer done()
		return pastNames(context.Background(), os.Stdout, st, *apply)
	case "refused":
		return pastRefusedCmd(args[1:])
	case "topics":
		return pastTopicsCmd(args[1:])
	}
	return errors.New(pastReadingsUsage)
}

// pastPlan is what becomes of the past entities; named is how often this
// database's own readings name each.
type pastPlan struct {
	reg   *entities.Registry
	steps []entities.PastStep
	named []int
	twice entities.Compared
}

func planPast(ctx context.Context, st *store.Store, accepted func(id string) bool) (*pastPlan, error) {
	past, err := st.PastEntities(ctx)
	if err != nil {
		return nil, err
	}
	reg, err := st.LoadRegistry(ctx)
	if err != nil {
		return nil, err
	}
	twice, err := st.ReadTwice(ctx)
	if err != nil {
		return nil, err
	}
	p := &pastPlan{reg: reg}
	past, p.twice = entities.LearnPast(reg, past, twice)
	since, err := st.PastSince(ctx)
	if err != nil {
		return nil, err
	}
	since.Accepted = accepted
	p.steps = entities.PlanPast(reg, past, since)
	p.named, err = st.NamedSince(ctx, since, p.steps)
	return p, err
}

// pastNames works out the entities the past readings carry the IDs of, and
// what becomes of each on today's list; with apply it brings them back.
func pastNames(ctx context.Context, w io.Writer, st *store.Store, apply bool) error {
	plan, err := planPast(ctx, st, nil)
	if err != nil {
		return err
	}
	reg, steps, named, cmpd := plan.reg, plan.steps, plan.named, plan.twice
	type sum struct{ ids, past, since int }
	add := func(s *sum, i int) {
		s.ids, s.past, s.since = s.ids+1, s.past+steps[i].Past.Mentions, s.since+named[i]
	}
	fates := map[entities.PastFate]*sum{}
	type refusal struct{ ids, past, byWord, byWordPast int }
	refused := map[entities.PastFate]map[string]*refusal{entities.PastRefused: {}, entities.PastUndone: {}}
	var all, hinted sum
	sure, hints, taken := 0, 0, 0
	for i, s := range steps {
		if fates[s.Fate] == nil {
			fates[s.Fate] = &sum{}
		}
		add(fates[s.Fate], i)
		add(&all, i)
		if kinds := refused[s.Fate]; kinds != nil {
			r := cmp.Or(kinds[s.Past.Type], &refusal{})
			kinds[s.Past.Type] = r
			r.ids, r.past = r.ids+1, r.past+s.Past.Mentions
			if s.ByWord {
				r.byWord, r.byWordPast = r.byWord+1, r.byWordPast+s.Past.Mentions
			}
		}
		if len(s.Hints) > 0 {
			add(&hinted, i)
		}
		sure, hints, taken = sure+len(s.Sure), hints+len(s.Hints), taken+s.Taken
	}
	o := &ew{w: w}
	o.printf("entities the past readings carry the ID of, and how often each group is named: in those readings, and in this database's own since\n")
	o.printf("  %6d entities, %9d and %9d times: all (today's list has %d)\n", all.ids, all.past, all.since, reg.Len())
	for _, f := range []struct {
		fate entities.PastFate
		says string
	}{
		{entities.PastSame, "known today by the same ID"},
		{entities.PastNew, "not known today: they come back with their ID"},
		{entities.PastBack, "known today by another ID that fewer readings carry: the past one stays, today's becomes a former ID"},
		{entities.PastFormer, "known today by another ID that a person decided, a client follows, the past had too or more readings carry: that one stays, the past one becomes a former ID"},
		{entities.PastRefused, "left out: the name was refused since"},
		{entities.PastUndone, "came back although the name was refused since: --apply takes them off again"},
		{entities.PastPrivate, "left out: a private person"},
	} {
		n := cmp.Or(fates[f.fate], &sum{})
		o.printf("  %6d entities, %9d and %9d times: %s\n", n.ids, n.past, n.since, f.says)
		for _, typ := range slices.Sorted(maps.Keys(refused[f.fate])) {
			r := refused[f.fate][typ]
			o.printf("    %6d %s, %d times; of these only by a word of the texts, not by the list's own name: %d, %d times\n", r.ids, typ, r.past, r.byWord, r.byWordPast)
		}
	}
	o.printf("texts read twice, then and since: %d, naming %d IDs then\n", cmpd.Texts, cmpd.IDs)
	o.printf("  %6d named by the same ID since, %d by another ID of the same, %d without an ID, by a name that is theirs\n", cmpd.Same, cmpd.OtherID, cmpd.Spelling)
	o.printf("  %6d perhaps: something else of the sort stands there; %d not named since\n", cmpd.Perhaps, cmpd.NotNamed)
	o.printf("  of %d names since: %d where nothing of the sort was named then (%d with an ID), %d where something else was\n", cmpd.Now, cmpd.NowNew, cmpd.NowNewID, cmpd.NowPerhaps)
	o.printf("  %6d of today's entities stand where one of those did, under an unlike name: left apart\n", cmpd.Unlike)
	o.printf("  spellings learned from them: %d sure ones, from 3 texts or more each, and %d hints, from 2 or more; %d found in one text only are left out\n", cmpd.Sure, cmpd.Hints, cmpd.Once)
	o.printf("  %d everyday words among them, that mostly aren't the name where they stand: a hint at most\n", cmpd.Everyday)
	o.printf("spellings to add: %d sure ones, and %d as a hint only (of %d entities, named %d and %d times); %d not, as another entity has them today\n",
		sure, hints, hinted.ids, hinted.past, hinted.since, taken)
	if o.err != nil || !apply {
		o.printf("nothing changed: --apply brings them back\n")
		return o.err
	}
	linked, err := st.RestoreEntities(ctx, steps)
	if err != nil {
		return err
	}
	if reg, err = st.LoadRegistry(ctx); err != nil {
		return err
	}
	o.printf("done: today's list has %d; %d names in this database's own readings got an ID\n", reg.Len(), linked)
	return o.err
}

func pastCopyCmd(args []string) error {
	fs := flag.NewFlagSet("past-readings copy", flag.ExitOnError)
	from := fs.String("from", "", "the readings made from this day on (UTC, 2026-11-01)")
	until := fs.String("until", "", "until this day, not included; before 2026-12-23, when this database began")
	step := fs.Uint64("step", 30_000, "read about this many rows at a time")
	pause := fs.Duration("pause", time.Second, "wait this long between two steps")
	perHour := fs.Uint64("rows-per-hour", 9_000_000, "read at most this many rows in any hour: the run waits rather than go over it (the login has 18 million)")
	leaveOut := fs.String("leave-out", "careem,baly", "leave out the readings that name one of these entities or matched one, so that their items are read again: until 22 December the everyday words \"كريم\" and \"بلي\" were taken for the two delivery apps")
	dryRun := fs.Bool("dry-run", false, "count, but keep nothing")
	cfg := config.MustLoadFromFlags(fs, args)
	plog.Setup("sb-analysis", cfg.Log.Level, cfg.Log.Format)
	w, err := (&archiveRun{from: *from, until: *until, sample: 1, rows: 1}).window()
	if err != nil {
		return errors.New("past-readings copy needs --from and --until as 2026-11-01 and 2026-12-01")
	}
	if *step < 1 || *perHour < 1 {
		return errors.New("--step and --rows-per-hour need at least 1")
	}
	ctx := context.Background()
	st, done, err := storeOf(cfg)
	if err != nil {
		return err
	}
	defer done()
	c, err := archive.ConfigFromEnv(os.Getenv)
	if err != nil {
		return err
	}
	db, err := archive.Open(ctx, c, "sb-analysis-past-readings")
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	pc := &pastCopy{store: st, today: pipeline.PastToday(cfg.Analysis.Routes), leaveOut: strings.Split(*leaveOut, ","), dryRun: *dryRun}
	if pc.topics, err = st.TopicIDs(ctx); err != nil {
		return err
	}
	b := &dialecttrain.Budget{Name: "past-readings", PerHour: *perHour, Log: slog.Default()}
	steps := 0
	err = db.Readings(ctx, w, *step, b, func(rs []archive.Reading) error {
		if err := pc.add(ctx, rs); err != nil {
			return err
		}
		if steps++; steps%10 == 0 {
			slog.Info("past-readings: copying", "readings", pc.found, "kept", pc.kept(), "rows_read", b.Used())
		}
		time.Sleep(*pause)
		return nil
	})
	if err != nil {
		return fmt.Errorf("stopped after %d readings (%d kept; a new run goes over all of them again, and changes nothing about those kept): %w",
			pc.found, pc.kept(), err)
	}
	if err := pc.print(os.Stdout, *from, *until, b.Used()); err != nil || *dryRun {
		return err
	}
	return printPastHeld(ctx, os.Stdout, st)
}

// pastCopy keeps the readings that can serve today, and counts.
type pastCopy struct {
	store    *store.Store
	today    store.PastToday
	leaveOut []string
	topics   map[string]bool
	dryRun   bool

	found   int // readings read
	posts   int // kept
	comment int
	left    map[string]int // items left out, by reason
	// Topics the kept readings name that this database never had, with the
	// number of readings each; missing: the readings with at least one.
	gone    map[string]int
	missing int
}

func (c *pastCopy) kept() int { return c.posts + c.comment }

// Why an item's reading is left out: it is read again when it comes in.
const (
	pastRefused  = "refused by the AI, or empty"
	pastNoHash   = "without a usable input hash"
	pastOlder    = "read with older questions"
	pastModel    = "read by a model not in use today"
	pastLeaveOut = "linked to an entity of --leave-out"
)

// why says why a reading isn't kept, "" when it is.
func (c *pastCopy) why(r *archive.Reading) string {
	switch {
	case r.Result.Refused || r.Result.Sentiment == "":
		return pastRefused
	case len(r.InputHash) != 32:
		return pastNoHash
	case r.Prov.PromptVersion != c.today.Prompt || r.Prov.SchemaVersion != c.today.Schema:
		return pastOlder
	case !slices.Contains(c.today.Models, r.Prov.Model):
		return pastModel
	case slices.ContainsFunc(r.EntityIDs, func(id string) bool { return slices.Contains(c.leaveOut, id) }):
		return pastLeaveOut
	}
	return ""
}

// add takes a step's readings: of an item's the newest is its reading, an
// audit's never. It is kept or left out; an older one never takes its place.
func (c *pastCopy) add(ctx context.Context, rs []archive.Reading) error {
	if c.left == nil {
		c.left, c.gone = map[string]int{}, map[string]int{}
	}
	c.found += len(rs)
	newest := map[string]*archive.Reading{}
	for i := range rs {
		r := &rs[i]
		if o := newest[r.ContentID]; !r.Audit && (o == nil || r.Version > o.Version) {
			newest[r.ContentID] = r
		}
	}
	var keep []store.PastReading
	for _, id := range slices.Sorted(maps.Keys(newest)) {
		r := newest[id]
		if why := c.why(r); why != "" {
			c.left[why]++
			continue
		}
		if strings.Contains(id, ":comment:") {
			c.comment++
		} else {
			c.posts++
		}
		missing := false
		for _, t := range r.Result.Topics {
			if !strings.HasPrefix(t, "@") && !c.topics[t] {
				c.gone[t]++
				missing = true
			}
		}
		if missing {
			c.missing++
		}
		keep = append(keep, store.PastReading{ContentID: id, InputHash: r.InputHash, Version: r.Version, Route: r.Route, Prov: r.Prov, Result: r.Result})
	}
	if c.dryRun {
		return nil
	}
	for part := range slices.Chunk(keep, 1000) {
		if _, err := c.store.SavePast(ctx, part); err != nil {
			return err
		}
	}
	return nil
}

func (c *pastCopy) print(w io.Writer, from, until string, rows uint64) error {
	o := &ew{w: w}
	did := "kept"
	if c.dryRun {
		did = "would be kept (--dry-run)"
	}
	o.printf("the platform's readings from %s until %s: %d read (%d rows read there)\n", from, until, c.found, rows)
	o.printf("%s: %d posts, %d comments\n", did, c.posts, c.comment)
	for _, why := range slices.SortedFunc(maps.Keys(c.left), func(a, b string) int { return cmp.Or(cmp.Compare(c.left[b], c.left[a]), cmp.Compare(a, b)) }) {
		o.printf("left out: %d items, %s\n", c.left[why], why)
	}
	o.printf("topics this database never had: %d, named by %d of the readings kept (they keep them)\n", len(c.gone), c.missing)
	return o.err
}

// printPastHeld prints how many past readings are held, how many of them
// were taken, and their size on disk.
func printPastHeld(ctx context.Context, w io.Writer, st *store.Store) error {
	ts, bytes, err := st.PastReport(ctx)
	if err != nil {
		return err
	}
	o := &ew{w: w}
	o.printf("held in analysis.past_readings (%d MB on disk):\n", bytes/1e6)
	for _, t := range ts {
		o.printf("  %s %s: %d, taken %d\n", t.Platform, t.Kind, t.Readings, t.Taken)
	}
	if len(ts) == 0 {
		o.printf("  none\n")
	}
	return o.err
}
