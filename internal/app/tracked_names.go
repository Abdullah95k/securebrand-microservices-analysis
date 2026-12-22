package app

import (
	"context"
	"log/slog"
	"math"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ingest"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// The names the portal's organisations follow (portal.tracked_names.v1,
// owner D-112). Logs and metrics carry counts, never a name.

const (
	// namesEvery: how soon a new set is looked for in the comments.
	namesEvery = 30 * time.Second
	// namesStored: the latest stored comments a new set is counted over.
	namesStored = 100_000
	// namesJudge: how often the names are judged by their counts.
	namesJudge = 5 * time.Minute
	// The search of the held comments: how many at a time, and for how long
	// each minute; and how many of those found are read a minute.
	namesSlice     = 5000
	namesSearch    = 40 * time.Second
	namesHeldBatch = 500
	// The report's windows, in whole days.
	TrackedNamesDays     = 7
	TrackedNamesCostDays = 7
)

// trackedNames stores each new set.
func (a *App) trackedNames(ctx context.Context) error {
	c, err := ingest.NewTrackedNames(a.Kafka, a.Cfg.Analysis.Names.ConsumerGroup, a.Store)
	if err != nil {
		return err
	}
	return c.Run(ctx)
}

// loadNames has arriving comments looked through for the set held, when it
// or a name's state is newer than those looked for now.
func (a *App) loadNames(ctx context.Context, st store.NameSetState) error {
	f := a.Pipeline.Names()
	if st.EventID == "" || f != nil && f.EventID == st.EventID && f.StatesAt.Equal(st.StatesAt) {
		return nil
	}
	next, err := a.Store.LoadNames(ctx)
	if err != nil {
		return err
	}
	a.Pipeline.SetNames(next)
	if f == nil || f.EventID != next.EventID {
		slog.Info("analysis: comments are looked through for the tracked names", "event_id", next.EventID, "names", next.Len())
	}
	return nil
}

// lookForNames keeps the names looked for current, counts a new set over
// the comments stored, once, on one pod, and judges the names.
func (a *App) lookForNames(ctx context.Context) error {
	release, hold := NameChoices(a.Cfg.Analysis.Names)
	var judged time.Time
	var event string
	unknown := map[store.NameChoice]bool{} // said once
	return Every(ctx, "tracked-names", namesEvery, func(ctx context.Context) error {
		st, err := a.Store.NameSetState(ctx)
		if err != nil {
			return err
		}
		now := time.Now()
		NamesWarnings(st, now)
		if err := a.loadNames(ctx, st); err != nil || st.EventID == "" {
			return err
		}
		if f := a.Pipeline.Names(); st.ToCount(now) && f.EventID == st.EventID {
			n, done, err := a.Store.CountStoredNames(ctx, f, namesStored)
			if err != nil {
				return err
			}
			if done {
				judged = time.Time{}
				slog.Info("analysis: tracked names counted over the stored comments", "event_id", f.EventID, "comments", n.Comments,
					"named", n.Named, "extra", n.Extra)
			}
		}
		if event == st.EventID && now.Sub(judged) < namesJudge {
			return nil
		}
		j, err := a.Store.JudgeNames(ctx, now, release, hold)
		if err != nil || j.EventID == "" {
			return err
		}
		event, judged = j.EventID, now
		NamesJudged(j, a.Cfg.Analysis.Names.Apply)
		for _, c := range j.Unknown {
			if !unknown[c] {
				unknown[c] = true
				slog.Warn("analysis: a choice about a tracked name points at none we held", "event_id", c.EventID, "place", c.Place)
			}
		}
		return nil
	})
}

// NameChoices are the settings' choices about single names; Validate has
// checked them.
func NameChoices(c config.AnalysisNames) (release, hold []store.NameChoice) {
	read := func(list []string) (out []store.NameChoice) {
		for _, s := range list {
			if event, place, err := config.NameChoice(s); err == nil {
				out = append(out, store.NameChoice{EventID: event, Place: place})
			}
		}
		return out
	}
	return read(c.Release), read(c.HoldBack)
}

// NamesJudged sets the gauges and logs what changed: a name by its place
// in the record's list, never the word.
func NamesJudged(j store.NameJudging, apply bool) {
	for _, state := range []string{store.NameNew, store.NameTrial, store.NameOver, store.NamePassed, store.NameReleased, store.NameHeld} {
		ametrics.NamesState.WithLabelValues(state).Set(float64(j.States[state]))
	}
	ametrics.NamesLoud.Set(float64(j.Loud))
	if j.Changed > 0 {
		slog.Info("analysis: tracked names judged", "event_id", j.EventID, "changed", j.Changed, "states", j.States, "apply", apply)
	}
	percent := func(share float64) float64 { return Round2(100 * share) }
	for _, n := range j.HeldBack {
		slog.Warn("analysis: a tracked name is held back: too many comments hold it for a new name", "event_id", j.EventID,
			"place", n.Place, "percent", percent(n.Share), "apply", apply)
	}
	for _, n := range j.NewlyLoud {
		slog.Warn("analysis: a tracked name is in many of the day's comments; it stays read", "event_id", j.EventID,
			"place", n.Place, "percent", percent(n.Share), "apply", apply)
	}
}

// readHeldNames searches the comments held unread for the names read, and
// reads those found within the day's limit.
func (a *App) readHeldNames(ctx context.Context) error {
	return Every(ctx, "tracked-names-held", time.Minute, func(ctx context.Context) error {
		f := a.Pipeline.Names()
		if f == nil {
			return nil
		}
		looked, found := 0, 0
		for until := time.Now().Add(namesSearch); ; {
			r, err := a.Store.SearchHeldNames(ctx, time.Now(), f, namesSlice)
			if err != nil {
				return err
			}
			looked, found = looked+r.Looked, found+r.Found
			if !r.More || time.Now().After(until) {
				break
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(200 * time.Millisecond): // room for the rest of the database's work
			}
		}
		if looked > 0 {
			slog.Info("analysis: held comments searched for tracked names", "comments", looked, "found", found)
		}
		run, err := a.Store.ReadHeldNames(ctx, time.Now(), f, namesHeldBatch, a.Pipeline.Plan)
		for platform, reasons := range run.Read {
			for reason, n := range reasons {
				if n > 0 {
					ametrics.CommentReads.WithLabelValues(platform, reason).Add(float64(n))
				}
			}
		}
		if run.N > 0 {
			ametrics.NamesReads.WithLabelValues("held").Add(float64(run.N))
			slog.Info("analysis: held comments read for tracked names", "comments", run.N)
		}
		if err != nil {
			return err
		}
		read, waiting, err := a.Store.NamesToday(ctx, time.Now())
		if err != nil {
			return err
		}
		ametrics.NamesUsed.Set(float64(read) / float64(a.Cfg.Analysis.Names.DailyLimit))
		ametrics.NamesWaiting.Set(float64(waiting))
		return nil
	})
}

// NamesWarnings sets the gauges for a set that looks like a fault in the
// portal: empty, or, for a day after it came, more than half of the names
// gone.
func NamesWarnings(st store.NameSetState, now time.Time) {
	on := func(kind string, is bool) {
		v := 0.0
		if is {
			v = 1
		}
		ametrics.NamesWarning.WithLabelValues(kind).Set(v)
	}
	ametrics.Names.Set(float64(st.Names))
	on("empty", st.EventID != "" && st.Names == 0)
	on("halved", st.Halved() && now.Sub(st.StoredAt) < 24*time.Hour)
}

// TrackedNamesLog is the report's totals as log attributes, with the places
// of the first 20 names in more than 1% of all comments: never a name.
func TrackedNamesLog(r store.NamesReport) []any {
	attrs := []any{"event_id", r.Set.EventID, "names", r.Set.Names, "days", r.Days}
	per := func(n int64) float64 { return Round2(float64(n) / float64(r.Days)) }
	if r.Days > 0 {
		attrs = append(attrs, "comments_per_day", per(r.Total.Comments), "named_per_day", per(r.Total.Named),
			"extra_per_day", per(r.Total.Extra))
		if r.PerComment > 0 {
			attrs = append(attrs, "est_usd_per_day", Round2(float64(r.Total.Extra)/float64(r.Days)*r.PerComment))
		}
	}
	if r.PerComment > 0 {
		attrs = append(attrs, "usd_per_comment", r.PerComment)
	}
	var places []int
	for _, l := range r.Lines {
		if l.Common() && len(places) < 20 {
			places = append(places, l.Place)
		}
	}
	return append(attrs, "over_1_percent", r.Common(), "over_1_percent_places", places)
}

// trackedNamesTotals refreshes the report's totals, at start and then
// daily. Every ingest pod counts the same ones.
func (a *App) trackedNamesTotals(ctx context.Context) error {
	return Every(ctx, "tracked-names-totals", 24*time.Hour, func(ctx context.Context) error {
		r, err := a.Store.NamesReport(ctx, time.Now(), TrackedNamesDays, TrackedNamesCostDays)
		if err != nil || r.Set.EventID == "" {
			return err
		}
		ametrics.NamesCommon.Set(float64(r.Common()))
		extra, usd := math.NaN(), math.NaN() // not measured yet, never a quiet 0
		if r.Days > 0 {
			extra = float64(r.Total.Extra) / float64(r.Days)
			if r.PerComment > 0 {
				usd = extra * r.PerComment
			}
		}
		ametrics.NamesExtra.Set(extra)
		ametrics.NamesUSD.Set(usd)
		slog.Info("analysis: tracked names report", TrackedNamesLog(r)...)
		return nil
	})
}
