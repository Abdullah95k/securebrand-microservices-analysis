package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/dialect"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/dialecttrain"
	plog "github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/log"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/pg"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

const dialectUsage = `usage: sb-analysis dialect train [--days 90] [--until YYYY-MM-DD] [--kinds comment] [--max-rows-read 15000000]
                           [--rows-per-hour 15000000] [--estimate] [--dry-run] [--max-n 4] [--min-df 5] [--bits 22]
       sb-analysis dialect models [--limit 10]`

// dialectCmd trains the local dialect detector (D-101 L2) from the AI's
// labels in the platform's ClickHouse, or lists the models kept.
func dialectCmd(args []string) error {
	if len(args) == 0 {
		return errors.New(dialectUsage)
	}
	switch args[0] {
	case "train":
		return dialectTrainCmd(args[1:])
	case "models":
		return dialectModelsCmd(args[1:])
	}
	return errors.New(dialectUsage)
}

// openStore loads the config (flags parsed into fs first) and opens the
// analysis database alone: no Kafka, Valkey, S3 or AI provider.
func openStore(fs *flag.FlagSet, args []string) func() (*store.Store, func(), error) {
	cfg := config.MustLoadFromFlags(fs, args)
	plog.Setup("sb-analysis", cfg.Log.Level, cfg.Log.Format)
	return func() (*store.Store, func(), error) { return storeOf(cfg) }
}

// storeOf opens the analysis database of a config.
func storeOf(cfg *config.Config) (*store.Store, func(), error) {
	db, err := pg.Open(context.Background(), analysisDSN(cfg), 2)
	if err != nil {
		return nil, nil, err
	}
	loc, err := time.LoadLocation(cfg.Analysis.Timezone)
	if err != nil {
		loc = time.UTC
	}
	st := store.New(db, loc)
	st.CommentShare = cfg.Analysis.Comments.SampleShare
	st.FullOwn = cfg.Analysis.Comments.Full.OwnPages
	st.NamesHeldDays = cfg.Analysis.Names.HeldDays
	if n := cfg.Analysis.Names; n.Apply {
		st.NamesLimit = n.DailyLimit
	}
	return st, db.Close, nil
}

// dialectTrainCmd reads the labels and texts (ClickHouse, the Secret
// clickhouse-ro's keys in the environment), trains, calibrates and
// measures a model, and keeps it in analysis.dialect_models. Counts only
// are logged and printed.
func dialectTrainCmd(args []string) error {
	fs := flag.NewFlagSet("dialect train", flag.ExitOnError)
	days := fs.Int("days", 90, "read the analyses of the last n days (before --until)")
	until := fs.String("until", "", "read the analyses before this day (YYYY-MM-DD, UTC; default: tomorrow, so today is read)")
	kinds := fs.String("kinds", "comment", "the kinds of item to train on: comment, post or both (comma-separated)")
	maxRows := fs.Uint64("max-rows-read", 15_000_000, "the most rows the run may read in ClickHouse (0: no cap); checked before any text is read")
	perHour := fs.Uint64("rows-per-hour", 15_000_000, "the most rows read in any hour (0: no pacing): the run waits rather than go over analysis_ro's hourly quota")
	estimate := fs.Bool("estimate", false, "print how many rows a run would read, from ClickHouse's index alone, and stop")
	dryRun := fs.Bool("dry-run", false, "train and measure, but don't keep the model")
	maxN := fs.Int("max-n", 4, "n-grams of 1 to n letters")
	minDF := fs.Int("min-df", 5, "keep an n-gram bucket seen in at least this many texts")
	bits := fs.Int("bits", dialect.DefaultBits, "n-gram buckets: 2^bits (22: about 120 MB to train)")
	open := openStore(fs, args)

	o := dialecttrain.Options{MaxN: *maxN, MinDF: *minDF, Bits: *bits}
	end := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, 1)
	if *until != "" {
		t, err := time.Parse("2006-01-02", *until)
		if err != nil {
			return fmt.Errorf("--until: %w", err)
		}
		end = t
	}
	if *days < 1 {
		return errors.New("--days must be 1 or more")
	}
	o.Window = dialecttrain.Window{From: end.AddDate(0, 0, -*days), Until: end}
	for _, k := range strings.Split(*kinds, ",") {
		k = strings.TrimSpace(k)
		if k != "comment" && k != "post" {
			return fmt.Errorf("--kinds: %q is neither comment nor post", k)
		}
		o.Kinds = append(o.Kinds, k)
	}
	if _, err := dialect.NewTrainer(o.MaxN, o.MinDF, o.Bits); err != nil && !*estimate {
		return err
	}

	chc, err := archive.ConfigFromEnv(os.Getenv)
	if err != nil {
		return err
	}
	ctx := context.Background()
	src, err := dialecttrain.OpenCH(ctx, chc)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	log := slog.Default()
	log.Info("dialect-train: start", "from", o.From.Format("2006-01-02"), "until", o.Until.Format("2006-01-02"), "kinds", o.Kinds,
		"max_rows_read", *maxRows, "rows_per_hour", *perHour, "estimate", *estimate, "dry_run", *dryRun)

	if *estimate {
		p, err := dialecttrain.Estimate(ctx, src, o)
		if err != nil {
			return err
		}
		return printDialectPlan(os.Stdout, p, *maxRows, *perHour)
	}
	b := &dialecttrain.Budget{Total: *maxRows, PerHour: *perHour, Log: log}
	res, err := dialecttrain.Train(ctx, src, o, b, log)
	if err != nil {
		return err
	}
	var id int64
	if !*dryRun {
		data, err := res.Model.Encode()
		if err != nil {
			return err
		}
		trained, _ := json.Marshal(res.Counts)
		eval, _ := json.Marshal(res.Eval)
		st, closeDB, err := open()
		if err != nil {
			return err
		}
		defer closeDB()
		id, err = st.SaveDialectModel(ctx, store.DialectModel{Source: "clickhouse", WindowStart: o.From, WindowEnd: o.Until, Kinds: o.Kinds,
			Classes: res.Model.Classes, MaxN: res.Model.MaxN, MinDF: res.Model.MinDF, Bits: res.Model.Bits, Temperature: res.Model.Temperature,
			Features: res.Model.Features(), Trained: trained, Evaluation: eval, RowsRead: int64(res.RowsRead), Model: data}) // #nosec G115 -- rows read
		if err != nil {
			return err
		}
	}
	log.Info("dialect-train: done", "model_id", id, "accuracy", res.Eval.Accuracy, "test_items", res.Eval.Items,
		"temperature", res.Model.Temperature, "features", res.Model.Features(), "rows_read", res.RowsRead)
	return printDialectResult(os.Stdout, res, id)
}

// ew writes until the first error, and keeps it.
type ew struct {
	w   io.Writer
	err error
}

func (e *ew) printf(format string, a ...any) {
	if e.err == nil {
		_, e.err = fmt.Fprintf(e.w, format, a...)
	}
}

// printDialectPlan writes the rows a run would read.
func printDialectPlan(w io.Writer, p *dialecttrain.Plan, maxRows, perHour uint64) error {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	t := &ew{w: tw}
	t.printf("read\trows (estimate)\n")
	t.printf("labels (item_analysis)\t%d\n", p.Labels)
	for _, x := range p.Texts {
		t.printf("%s texts %s\t%d\n", x.Kind, x.Month.Format("2006-01"), x.Rows)
	}
	t.printf("total\t%d\n", p.Total)
	if t.err != nil {
		return t.err
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	o := &ew{w: w}
	o.printf("(a run also counts up to 2 rows per labelled item: the IDs sent with each read; and reads only the months and platforms with labelled items)\n")
	switch {
	case maxRows > 0 && p.Total > maxRows:
		o.printf("over --max-rows-read %d: a run stops before reading texts unless the cap is raised (or fewer --days)\n", maxRows)
	case perHour > 0:
		o.printf("at --rows-per-hour %d, about %d hour(s) of reading at least\n", perHour, (p.Total+perHour-1)/perHour)
	}
	return o.err
}

// printDialectResult writes a run's counts and its agreement with the AI's
// labels on the texts held out.
func printDialectResult(w io.Writer, res *dialecttrain.Result, id int64) error {
	o := &ew{w: w}
	if id > 0 {
		o.printf("model %d kept\n", id)
	} else {
		o.printf("model not kept (--dry-run)\n")
	}
	o.printf("labelled items read: %s; text not found: %d; rows read: %d in %d reads of texts\n", counts(res.Labels), res.NotFound,
		res.RowsRead, res.Passes)
	c := res.Counts
	o.printf("texts: train %s; calibrate %d; test %d; duplicates dropped %d; no Arabic words %d\n", counts(c.Train), c.Calibrate, c.Test,
		c.Duplicates, c.NoLetters)
	o.printf("model: %d n-gram buckets, temperature %g\n", res.Model.Features(), res.Model.Temperature)
	ev := res.Eval
	o.printf("agreement with the AI's labels on %d held-out texts: %.3f (%d with no n-gram known)\n", ev.Items, ev.Accuracy, ev.Unknown)
	if o.err != nil {
		return o.err
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	t := &ew{w: tw}
	t.printf("dialect\tAI's\tmodel's\tagreeing\n")
	for _, ce := range ev.Classes {
		t.printf("%s\t%d\t%d\t%d\n", ce.Class, ce.Support, ce.Predicted, ce.Correct)
	}
	t.printf("min confidence\tcoverage\tagreement\n")
	for _, th := range ev.Thresholds {
		t.printf("%.2f\t%.3f\t%.3f\n", th.MinConfidence, th.Coverage, th.Accuracy)
	}
	if t.err != nil {
		return t.err
	}
	return tw.Flush()
}

func counts(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s %d", k, m[k])
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ", ")
}

// dialectModelsCmd lists the models kept, newest first (counts only).
func dialectModelsCmd(args []string) error {
	fs := flag.NewFlagSet("dialect models", flag.ExitOnError)
	limit := fs.Int("limit", 10, "list the newest n models")
	open := openStore(fs, args)
	st, closeDB, err := open()
	if err != nil {
		return err
	}
	defer closeDB()
	list, err := st.DialectModels(context.Background(), *limit)
	if err != nil {
		return err
	}
	return printDialectModels(os.Stdout, list)
}

func printDialectModels(w io.Writer, list []store.DialectModel) error {
	if len(list) == 0 {
		_, err := fmt.Fprintln(w, "no dialect model kept yet (sb-analysis dialect train)")
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	t := &ew{w: tw}
	t.printf("id\tcreated (UTC)\tanalyses read\tkinds\tdialects\tbuckets\ttemperature\tagreement\ttest texts\trows read\n")
	for _, m := range list {
		var ev dialect.Evaluation
		_ = json.Unmarshal(m.Evaluation, &ev)
		t.printf("%d\t%s\t%s to %s\t%s\t%s\t%d\t%g\t%.3f\t%d\t%d\n", m.ID, m.CreatedAt.UTC().Format("2006-01-02 15:04"),
			m.WindowStart.UTC().Format("2006-01-02"), m.WindowEnd.UTC().Format("2006-01-02"), strings.Join(m.Kinds, ","),
			strings.Join(m.Classes, ","), m.Features, m.Temperature, ev.Accuracy, ev.Items, m.RowsRead)
	}
	if t.err != nil {
		return t.err
	}
	return tw.Flush()
}
