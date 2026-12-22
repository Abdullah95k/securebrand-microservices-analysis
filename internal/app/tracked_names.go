package app

import (
	"context"
	"log/slog"
	"math"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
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

// lookForNames has arriving comments looked through for the set held, and
// counts a new set over the comments stored, once, on one pod.
func (a *App) lookForNames(ctx context.Context) error {
	var f *store.NameFinder
	return Every(ctx, "tracked-names", namesEvery, func(ctx context.Context) error {
		st, err := a.Store.NameSetState(ctx)
		if err != nil {
			return err
		}
		NamesWarnings(st, time.Now())
		if st.EventID == "" {
			return nil
		}
		if f == nil || f.EventID != st.EventID {
			if f, err = a.Store.LoadNames(ctx); err != nil {
				return err
			}
			a.Pipeline.SetNames(f)
			slog.Info("analysis: comments are looked through for the tracked names", "event_id", f.EventID, "names", f.Len())
		}
		if !st.CheckedAt.IsZero() || f.EventID != st.EventID {
			return nil
		}
		n, done, err := a.Store.CountStoredNames(ctx, f, namesStored)
		if done {
			slog.Info("analysis: tracked names counted over the stored comments", "event_id", f.EventID, "comments", n.Comments,
				"named", n.Named, "extra", n.Extra)
		}
		return err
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
