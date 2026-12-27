// Package vectors makes a vector for every text the platform's ClickHouse
// keeps: posts, comments, and what the AI read, saw and heard in pictures and
// videos (docs/design/text-vectors.md). It finds the texts without one, has an
// outside model make it, and publishes it for ClickHouse.
package vectors

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

const (
	// stint is how long one run goes on (it ends when its last requests are
	// answered); the next one goes on from there.
	stint = 5 * time.Minute
	// settle is how long after they were written texts are looked for: by
	// then an insert under way has ended.
	settle = 2 * time.Minute
	// windowMost is the longest stretch of new texts looked at in one go,
	// after a pause of the job.
	windowMost = time.Hour
	// pagesAhead is how many pages may be under way beside the oldest one, so
	// that a slow answer holds up nothing.
	pagesAhead = 4
	// backoffMost is the longest pause after failures.
	backoffMost = 15 * time.Minute
	// olderShare is how much of the day's money older texts may use: the rest
	// is kept for new ones.
	olderShare = 0.85
)

// pageTexts is how many texts one look into ClickHouse takes (a test lowers it).
var pageTexts = 50_000

// platforms are the codes in the items' IDs, in the order of the search.
var platforms = []string{"fb", "ig", "tt", "yt"}

// Archive is the platform's ClickHouse (*archive.DB).
type Archive interface {
	CheckTexts(ctx context.Context, c archive.TextColumn, dims int) error
	FirstText(ctx context.Context, c archive.TextColumn) (time.Time, error)
	TextsWritten(ctx context.Context, c archive.TextColumn, w archive.Window, after string, n int, rows uint64, read *atomic.Uint64) ([]archive.HashedText, error)
	TextsAfter(ctx context.Context, c archive.TextColumn, month time.Time, platform, after string, n int, rows uint64, read *atomic.Uint64) ([]archive.HashedText, string, bool, error)
	WithVector(ctx context.Context, dims int, model string, hashes []string, rows uint64, read *atomic.Uint64) (map[string]bool, error)
}

// Vector is the vector of a text, or of a piece of a long one.
type Vector struct {
	Hash          string // the text's, 16 bytes
	Piece, Pieces int    // which piece, from 1, of how many
	// Start and End are the piece's place in the text, in code points; both 0
	// for a whole text.
	Start, End int
	Model      string
	Values     []int8
	MadeAt     time.Time
}

// Job makes the vectors.
type Job struct {
	Store *store.Store
	Cfg   config.AnalysisVectors
	// Open connects to ClickHouse, at the first need of it.
	Open func(context.Context) (Archive, error)
	// Embed asks the model for vectors of a length; it also gives the tokens
	// that are paid for.
	Embed func(ctx context.Context, dims int, texts []string) ([][]float32, int, error)
	// Price is what a million tokens cost, in USD.
	Price float64
	// Outbound is a text as it may leave the service (analysis.privacy).
	Outbound func(string) string
	// Publish hands vectors over to Kafka; they are safe there once it returns.
	Publish func(context.Context, []Vector) error
	Now     func() time.Time

	arch  Archive
	first map[string]time.Time // each source's oldest record
	hour  hour
	asked recent

	paidOut  time.Time // the day whose money is used up
	failures int
	notUntil time.Time
}

// source is a kind of text and its vectors' length.
type source struct {
	name string
	col  archive.TextColumn
	dims int
}

// sources are the texts that are switched on, in the order they are looked at.
func (j *Job) sources() []source {
	var out []source
	if j.Cfg.Posts {
		out = append(out, source{"posts", archive.PostTexts, j.Cfg.Dims})
	}
	if j.Cfg.Media {
		out = append(out, source{"text_in_image", archive.ImageTexts, j.Cfg.Dims}, source{"description", archive.DescriptionTexts, j.Cfg.Dims},
			source{"transcript", archive.TranscriptTexts, j.Cfg.Dims})
	}
	if j.Cfg.Comments {
		out = append(out, source{"comments", archive.CommentTexts, j.Cfg.CommentDims})
	}
	return out
}

// place is a source and how far it is.
type place struct {
	source
	at store.VectorSource
}

// Run makes vectors for some minutes: new texts first, then older ones. It
// stops for the day once the day's money is used up.
func (j *Job) Run(ctx context.Context) error {
	now := j.Now()
	if now.Before(j.notUntil) {
		return nil
	}
	_, err := j.Store.AloneOnVectors(ctx, func() error { return j.stint(ctx, now) })
	if err == nil || ctx.Err() != nil {
		j.failures, j.notUntil = 0, time.Time{}
		return nil
	}
	// Each try reads in ClickHouse before it asks, so they come less and
	// less often.
	j.failures++
	wait := min(time.Minute<<min(j.failures-1, 10), backoffMost)
	j.notUntil = j.Now().Add(wait)
	return fmt.Errorf("vectors (next try in %s): %w", wait, err)
}

func (j *Job) stint(ctx context.Context, now time.Time) error {
	places, err := j.places(ctx, now)
	if err != nil {
		return err
	}
	day, spent, err := j.Store.VectorDay(ctx, now)
	if err != nil {
		return err
	}
	ametrics.VectorsSpent.Set(spent)
	if j.paidOut.Equal(day) || spent >= j.Cfg.DailyUSD {
		return nil
	}
	if err := j.open(ctx); err != nil {
		return err
	}
	r := newRun(j, day, spent)
	for began := time.Now(); time.Since(began) < stint && ctx.Err() == nil && !r.failed(); {
		p, ok, err := j.next(ctx, places, r.spentNow() < olderShare*j.Cfg.DailyUSD)
		if err != nil {
			r.fail(err)
		}
		if err != nil || !ok {
			break
		}
		if ok, err = r.start(ctx, p); err != nil {
			r.fail(err)
		}
		if err != nil || !ok {
			break
		}
	}
	err = r.end(ctx)
	j.report(ctx, r)
	if errors.Is(err, errDayPaid) {
		j.paidOut = day
		slog.Info("analysis: no more vectors today, the day's money is used up", "usd", j.Cfg.DailyUSD)
		return nil
	}
	return err
}

// places gives how far each source is, and says so.
func (j *Job) places(ctx context.Context, now time.Time) ([]*place, error) {
	var out []*place
	late := time.Duration(0)
	for _, s := range j.sources() {
		at, err := j.Store.OpenVectorSource(ctx, s.name, j.Cfg.Name, s.dims, now)
		if err != nil {
			return nil, err
		}
		out = append(out, &place{s, at})
		late = max(late, now.Sub(at.NewFrom))
		done := 0.0
		if at.OldDone {
			done = 1
		}
		ametrics.VectorsOlderDone.WithLabelValues(s.name).Set(done)
	}
	ametrics.VectorsLate.Set(late.Seconds())
	return out, nil
}

// open connects to ClickHouse and makes sure that it has what is needed.
func (j *Job) open(ctx context.Context) error {
	if j.arch != nil {
		return nil
	}
	a, err := j.Open(ctx)
	if err != nil {
		return err
	}
	first := map[string]time.Time{}
	for _, s := range j.sources() {
		if err := a.CheckTexts(ctx, s.col, s.dims); err != nil {
			return err
		}
		if first[s.name], err = a.FirstText(ctx, s.col); err != nil {
			return err
		}
	}
	j.arch, j.first = a, first
	return nil
}

// page is some texts of a source, and how far the source is once they have
// their vectors.
type page struct {
	source source
	texts  []archive.HashedText
	after  store.VectorSource
}

// next looks the next texts up, the older ones only if they may use the day's
// money; false: there are none now, or this hour's rows are used up.
func (j *Job) next(ctx context.Context, places []*place, older bool) (page, bool, error) {
	for _, p := range places {
		if p.at.NewTo.IsZero() {
			until := j.Now().Add(-settle)
			if until.Sub(p.at.NewFrom) < j.Cfg.Every {
				continue
			}
			p.at.NewTo, p.at.NewAfter = earlier(until, p.at.NewFrom.Add(windowMost)), ""
		}
		var texts []archive.HashedText
		ok, err := j.hour.ask(j.Now(), j.Cfg.RowsPerHour, func(rows uint64, read *atomic.Uint64) (err error) {
			texts, err = j.arch.TextsWritten(ctx, p.col, archive.Window{From: p.at.NewFrom, Until: p.at.NewTo}, p.at.NewAfter, pageTexts, rows, read)
			return err
		})
		if err != nil || !ok {
			return page{}, false, err
		}
		if len(texts) < pageTexts {
			p.at.NewFrom, p.at.NewTo, p.at.NewAfter = p.at.NewTo, time.Time{}, ""
		} else {
			p.at.NewAfter = texts[len(texts)-1].Hash
		}
		return page{p.source, texts, p.at}, true, nil
	}
	if !j.Cfg.Older || !older {
		return page{}, false, nil
	}
	for _, p := range places {
		if p.at.OldDone {
			continue
		}
		if p.at.Platform == "" {
			p.at.Platform = platforms[0]
		}
		var texts []archive.HashedText
		var last string
		var more bool
		ok, err := j.hour.ask(j.Now(), j.Cfg.RowsPerHour, func(rows uint64, read *atomic.Uint64) (err error) {
			texts, last, more, err = j.arch.TextsAfter(ctx, p.col, p.at.Month, p.at.Platform, p.at.After, pageTexts, rows, read)
			return err
		})
		if err != nil || !ok {
			return page{}, false, err
		}
		if more {
			p.at.After = last
		} else {
			further(&p.at, j.first[p.name])
		}
		return page{p.source, texts, p.at}, true, nil
	}
	return page{}, false, nil
}

// further goes to the next platform, or to the month before; with none left the
// search is done.
func further(at *store.VectorSource, first time.Time) {
	at.After = ""
	for i, p := range platforms[:len(platforms)-1] {
		if at.Platform == p {
			at.Platform = platforms[i+1]
			return
		}
	}
	at.Month, at.Platform = at.Month.AddDate(0, -1, 0), platforms[0]
	at.OldDone = first.IsZero() || at.Month.AddDate(0, 1, 0).Compare(first) <= 0
}

func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// report says what a run has made, and how far the job is.
func (j *Job) report(ctx context.Context, r *work) {
	places, err := j.places(ctx, j.Now())
	s := r.sum()
	if err != nil || s.Requests == 0 {
		return
	}
	line := []any{"pieces", s.Texts, "requests", s.Requests, "tokens", s.Tokens, "usd", s.USD, "usd_today", r.spentNow()}
	for _, p := range places {
		if j.Cfg.Older && !p.at.OldDone {
			line = append(line, "older_"+p.name, p.at.Month.Format("2006-01")+" "+p.at.Platform)
		}
	}
	slog.Info("analysis: vectors made", line...)
}

// hour keeps what is read in ClickHouse within an amount of rows an hour.
type hour struct {
	from time.Time
	used uint64
}

// ask puts a question within the hour's rows; false: they don't suffice.
func (h *hour) ask(now time.Time, most uint64, q func(rows uint64, read *atomic.Uint64) error) (bool, error) {
	if now.Sub(h.from) >= time.Hour {
		h.from, h.used = now, 0
	}
	if h.used >= most {
		return false, nil
	}
	left := most - h.used
	var read atomic.Uint64
	err := q(left, &read)
	h.used += read.Load()
	if errors.Is(err, archive.ErrTooManyRows) && left < most {
		h.used = most // the next hour has room for it
		return false, nil
	}
	return err == nil, err
}
