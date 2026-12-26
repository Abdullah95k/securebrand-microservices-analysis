// Package dialecttrain trains the local dialect detector (D-101 L2) from
// the AI's labels: which posts and comments it found Arabic, and in which
// dialect, with each item's text. The labels and texts come from a Source
// (the platform's ClickHouse, read with analysis's own login); the model is
// kept in Postgres by the caller. Counts only are logged: never a text, an
// ID or an account.
package dialecttrain

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/dialect"
)

// Window is the analyses read: those observed in [From, Until).
type Window struct {
	From, Until time.Time
}

// Label is one item the AI found Arabic, with its dialect: the latest
// analysis of the item in the window, audits left out.
type Label struct {
	Platform, ID, Kind string
	Dialect            string // the AI's: iraqi, gulf, levantine, egyptian, msa or other
	ContentVersion     int64  // the version of the text the AI read
	Month              time.Time
}

// Pass is one read of texts: one kind (comment, post), one platform and the
// texts observed in one month. Platform "" is every platform (estimates).
type Pass struct {
	Kind, Platform string
	Month          time.Time
}

func (p Pass) String() string {
	return fmt.Sprintf("%s %s %s", p.Kind, p.Platform, p.Month.Format("2006-01"))
}

// Text is one stored version of an item's text.
type Text struct {
	ID      string
	Version int64
	Text    string
}

// Source gives the labels and texts. Each read takes the most rows it may
// read (0: no limit) and gives the rows it read.
type Source interface {
	Check(ctx context.Context, kinds []string) error
	EstimateLabels(ctx context.Context, w Window) (uint64, error)
	Labels(ctx context.Context, w Window, kinds []string, limit uint64, fn func(Label)) (uint64, error)
	EstimateTexts(ctx context.Context, p Pass) (uint64, error)
	Texts(ctx context.Context, p Pass, ids []string, limit uint64, fn func(Text)) (uint64, error)
}

// Kinds are the kinds of item a model can be trained on.
var Kinds = []string{"comment", "post"}

// AIDialects are the AI's dialect labels taken for training ("other" is
// Arabic of another dialect).
var AIDialects = []string{dialect.Iraqi, dialect.Gulf, dialect.Levantine, dialect.Egyptian, dialect.MSA, "other"}

// Options are a training run's settings.
type Options struct {
	Window
	Kinds             []string
	MaxN, MinDF, Bits int
}

// Result is a training run's outcome. Counts only, besides the model.
type Result struct {
	Model    *dialect.Model
	Eval     dialect.Evaluation
	Counts   dialect.RunCounts
	Labels   map[string]int // labelled items read, by the AI's dialect
	NotFound int            // labelled items whose text wasn't found
	Passes   int
	RowsRead uint64
}

// NeedRowsError is a read the budget can't allow.
type NeedRowsError struct {
	Need, Cap uint64
	PerHour   bool
}

func (e *NeedRowsError) Error() string {
	if e.PerHour {
		return fmt.Sprintf("one read needs about %d rows, over --rows-per-hour %d", e.Need, e.Cap)
	}
	return fmt.Sprintf("the run needs about %d rows read, over --max-rows-read %d", e.Need, e.Cap)
}

type spend struct {
	at   time.Time
	rows uint64
}

// Budget is how many rows a run may read: Total in all (0: no cap) and
// PerHour in any hour (0: no pacing). The hourly figure keeps the run under
// the login's quota (rows read per hour) by waiting before a read that
// would go over it.
type Budget struct {
	// Name is the job's, in the log ("dialect-train" when empty).
	Name           string
	Total, PerHour uint64
	Log            *slog.Logger
	Now            func() time.Time
	Sleep          func(context.Context, time.Duration) error
	used           uint64
	spent          []spend
}

// Used gives the rows read so far.
func (b *Budget) Used() uint64 { return b.used }

func (b *Budget) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

func (b *Budget) sleep(ctx context.Context, d time.Duration) error {
	if b.Sleep != nil {
		return b.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (b *Budget) lastHour(now time.Time) uint64 {
	keep := b.spent[:0]
	var n uint64
	for _, s := range b.spent {
		if now.Sub(s.at) < time.Hour {
			keep = append(keep, s)
			n += s.rows
		}
	}
	b.spent = keep
	return n
}

// Reserve waits until a read of about est rows fits the hourly figure and
// gives the most rows the read may take (0: no limit); an error when it
// can't fit.
func (b *Budget) Reserve(ctx context.Context, est uint64) (uint64, error) {
	if b.Total > 0 && b.used+est > b.Total {
		return 0, &NeedRowsError{Need: b.used + est, Cap: b.Total}
	}
	var hourLeft uint64
	if b.PerHour > 0 {
		if est > b.PerHour {
			return 0, &NeedRowsError{Need: est, Cap: b.PerHour, PerHour: true}
		}
		for {
			now := b.now()
			n := b.lastHour(now)
			if n+est <= b.PerHour {
				hourLeft = b.PerHour - n
				break
			}
			wait := b.spent[0].at.Add(time.Hour).Sub(now) + time.Second
			if b.Log != nil {
				b.Log.Info(cmp.Or(b.Name, "dialect-train")+": waiting for the hourly read allowance", "wait", wait.Round(time.Second),
					"read_last_hour", n, "next_read_estimate", est)
			}
			if err := b.sleep(ctx, wait); err != nil {
				return 0, err
			}
		}
	}
	var limit uint64
	if b.Total > 0 {
		limit = b.Total - b.used
	}
	if b.PerHour > 0 && (limit == 0 || hourLeft < limit) {
		limit = hourLeft
	}
	if limit == 0 && (b.Total > 0 || b.PerHour > 0) {
		limit = 1 // 0 would be no limit at all
	}
	return limit, nil
}

// Spend counts rows read.
func (b *Budget) Spend(rows uint64) {
	b.used += rows
	if b.PerHour > 0 {
		b.spent = append(b.spent, spend{b.now(), rows})
	}
}

// months gives the first day of each month from from's to until's, newest
// first.
func months(w Window) []time.Time {
	first := time.Date(w.From.Year(), w.From.Month(), 1, 0, 0, 0, 0, time.UTC)
	last := w.Until.Add(-time.Nanosecond).UTC()
	var out []time.Time
	for m := time.Date(last.Year(), last.Month(), 1, 0, 0, 0, 0, time.UTC); !m.Before(first); m = m.AddDate(0, -1, 0) {
		out = append(out, m)
	}
	return out
}

// Plan is what a run would read, before reading anything: the rows of the
// labels' table in the window, and of each kind's table in each month (every
// platform, as a run reads them when every platform has labelled items).
type Plan struct {
	Labels uint64
	Texts  []PassEstimate
	Total  uint64
}

// PassEstimate is one month of one kind's table.
type PassEstimate struct {
	Pass
	Rows uint64
}

// Estimate gives the plan of a run with these options, from the source's
// index alone (nothing is read).
func Estimate(ctx context.Context, src Source, o Options) (*Plan, error) {
	if err := src.Check(ctx, o.Kinds); err != nil {
		return nil, err
	}
	p := &Plan{}
	var err error
	if p.Labels, err = src.EstimateLabels(ctx, o.Window); err != nil {
		return nil, err
	}
	p.Total = p.Labels
	for _, k := range o.Kinds {
		for _, m := range months(o.Window) {
			n, err := src.EstimateTexts(ctx, Pass{Kind: k, Month: m})
			if err != nil {
				return nil, err
			}
			p.Texts = append(p.Texts, PassEstimate{Pass{Kind: k, Month: m}, n})
			p.Total += n
		}
	}
	return p, nil
}

type want struct {
	dialect string
	version int64
}

type group struct{ kind, platform string }

// Train reads the labels, then each labelled item's text, and trains,
// calibrates and measures a model. An item's text is looked for in the
// month its analysis was observed, then in the month before; texts are
// read one kind, platform and month at a time, each read only once.
func Train(ctx context.Context, src Source, o Options, b *Budget, log *slog.Logger) (*Result, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if err := src.Check(ctx, o.Kinds); err != nil {
		return nil, err
	}
	run, err := dialect.NewRun(o.MaxN, o.MinDF, o.Bits)
	if err != nil {
		return nil, err
	}
	res := &Result{Labels: map[string]int{}}

	est, err := src.EstimateLabels(ctx, o.Window)
	if err != nil {
		return nil, err
	}
	limit, err := b.Reserve(ctx, est)
	if err != nil {
		return nil, err
	}
	pending := map[group]map[time.Time]map[string]want{}
	read, err := src.Labels(ctx, o.Window, o.Kinds, limit, func(l Label) {
		d := l.Dialect
		if d == "other" {
			d = dialect.OtherArabic
		}
		g := group{l.Kind, l.Platform}
		if pending[g] == nil {
			pending[g] = map[time.Time]map[string]want{}
		}
		m := l.Month.UTC()
		if pending[g][m] == nil {
			pending[g][m] = map[string]want{}
		}
		if _, dup := pending[g][m][l.ID]; !dup {
			res.Labels[l.Dialect]++
		}
		pending[g][m][l.ID] = want{d, l.ContentVersion}
	})
	b.Spend(read)
	if err != nil {
		return nil, fmt.Errorf("labels: %w", err)
	}
	total := 0
	for _, n := range res.Labels {
		total += n
	}
	log.Info("dialect-train: labels read", "items", total, "by_dialect", res.Labels, "rows_read", read)
	if total == 0 {
		return nil, errors.New("no labelled items in the window")
	}

	// Every read the run may make, newest month first: each month with
	// labelled items, and the month before it for their texts not found.
	first := months(o.Window)
	firstMonth := first[len(first)-1]
	groups := make([]group, 0, len(pending))
	for g := range pending {
		groups = append(groups, g)
	}
	sort.Slice(groups, func(i, j int) bool {
		if groups[i].kind != groups[j].kind {
			return groups[i].kind < groups[j].kind
		}
		return groups[i].platform < groups[j].platform
	})
	type planned struct {
		Pass
		est uint64
	}
	var passes []planned
	var need uint64
	for _, g := range groups {
		ms := map[time.Time]bool{}
		for m := range pending[g] {
			ms[m] = true
			if prev := m.AddDate(0, -1, 0); !prev.Before(firstMonth) {
				ms[prev] = true
			}
		}
		sorted := make([]time.Time, 0, len(ms))
		for m := range ms {
			sorted = append(sorted, m)
		}
		sort.Slice(sorted, func(i, j int) bool { return sorted[i].After(sorted[j]) })
		for _, m := range sorted {
			p := Pass{Kind: g.kind, Platform: g.platform, Month: m}
			n, err := src.EstimateTexts(ctx, p)
			if err != nil {
				return nil, err
			}
			passes = append(passes, planned{p, n})
			need += n
		}
	}
	// The IDs sent with each read count as rows read too: each item's at
	// most twice (its month, and the month before).
	need += 2 * uint64(total) // #nosec G115 -- a count
	log.Info("dialect-train: texts to read", "reads", len(passes), "rows_estimate", need, "rows_read_so_far", b.Used())
	if b.Total > 0 && b.Used()+need > b.Total {
		return nil, &NeedRowsError{Need: b.Used() + need, Cap: b.Total}
	}

	carry := map[group]map[string]want{} // not found in the month after
	carryMonth := map[group]time.Time{}
	for _, p := range passes {
		g := group{p.Kind, p.Platform}
		ask := map[string]want{}
		for id, w := range pending[g][p.Month] {
			ask[id] = w
		}
		retry := carry[g]
		if !carryMonth[g].Equal(p.Month.AddDate(0, 1, 0)) {
			res.NotFound += len(retry) // a month between had nothing to read
			retry = nil
		}
		for id, w := range retry {
			if _, ok := ask[id]; !ok {
				ask[id] = w
			}
		}
		delete(carry, g)
		if len(ask) == 0 {
			continue
		}
		ids := make([]string, 0, len(ask))
		for id := range ask {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		limit, err := b.Reserve(ctx, p.est+uint64(len(ids)))
		if err != nil {
			return nil, err
		}
		best := map[string]Text{}
		read, err := src.Texts(ctx, p.Pass, ids, limit, func(t Text) {
			w, ok := ask[t.ID]
			if !ok {
				return
			}
			cur, have := best[t.ID]
			switch {
			case !have:
			case cur.Version == w.version:
				return
			case t.Version != w.version && t.Version < cur.Version:
				return
			}
			best[t.ID] = t
		})
		b.Spend(read)
		res.Passes++
		if err != nil {
			return nil, fmt.Errorf("texts (%s): %w", p.Pass, err)
		}
		for _, id := range ids { // in order, so a run is repeatable
			if t, ok := best[id]; ok {
				run.Add(id, t.Text, ask[id].dialect)
			}
		}
		next := map[string]want{}
		for id, w := range pending[g][p.Month] {
			if _, ok := best[id]; !ok {
				next[id] = w
			}
		}
		for id := range retry {
			if _, ok := best[id]; !ok {
				if _, first := pending[g][p.Month][id]; !first {
					res.NotFound++
				}
			}
		}
		carry[g], carryMonth[g] = next, p.Month
		log.Info("dialect-train: texts read", "kind", p.Kind, "platform", p.Platform, "month", p.Month.Format("2006-01"),
			"asked", len(ask), "found", len(best), "rows_read", read)
	}
	for _, c := range carry {
		res.NotFound += len(c)
	}
	res.Counts = run.Counts()
	res.RowsRead = b.Used()
	log.Info("dialect-train: texts taken", "train", res.Counts.Train, "calibrate", res.Counts.Calibrate, "test", res.Counts.Test,
		"duplicates", res.Counts.Duplicates, "no_arabic_words", res.Counts.NoLetters, "not_found", res.NotFound)
	m, ev, err := run.Finish()
	if err != nil {
		return nil, err
	}
	res.Model, res.Eval = m, ev
	return res, nil
}
