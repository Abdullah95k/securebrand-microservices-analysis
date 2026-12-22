package media

import (
	"context"
	"errors"
	"hash/fnv"
	"log/slog"
	"math"
	"time"

	"github.com/google/uuid"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// compared reports whether an image is in the sample a second model reads
// too (analysis.media.compare, D-108): a fixed share of the images, chosen
// by media ID. Videos, profile pictures and banners are left out.
func (w *Worker) compared(j core.MediaJob) bool {
	c := w.Cfg.Compare
	if !c.Enabled || j.IsVideo() || accountPicture(j) {
		return false
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(j.MediaID))
	return float64(h.Sum32()) < c.Share*(math.MaxUint32+1)
}

// compare has the second model read the picture of an image whose result is
// stored, in the background: the request is the one just answered, held in
// memory for at most compare.timeout. The file itself went as usual. One
// picture at a time: while the model is busy the next ones are left out, so
// the workers never wait for it. Nothing it does changes the result.
func (w *Worker) compare(ctx context.Context, j core.MediaJob, r *store.MediaResult, req provider.Request) {
	// Only against the route's own model, not its fallback.
	if r.Prov.Fallback || !w.compared(j) {
		return
	}
	if !w.comparing.TryLock() {
		ametrics.MediaComparisons.WithLabelValues("busy").Inc()
		return
	}
	w.compares.Add(1)
	go func() {
		defer w.compares.Done()
		defer w.comparing.Unlock()
		outcome, err := w.secondReading(ctx, j, r, req)
		if err != nil {
			slog.Warn("analysis: image not read by the second model", "outcome", outcome, "err", err)
		}
		ametrics.MediaComparisons.WithLabelValues(outcome).Inc()
	}()
}

// secondReading asks the second model and keeps its answer. An answer it
// can't use, or none in time, is kept as that; a server that can't be
// reached says nothing about the model, so nothing is kept.
func (w *Worker) secondReading(ctx context.Context, j core.MediaJob, r *store.MediaResult, req provider.Request) (string, error) {
	c := w.Cfg.Compare
	if n, err := w.P.Store.MediaCompared(ctx); err != nil {
		return "error", err
	} else if n >= c.MaxImages {
		return "full", nil
	}
	req.ID, req.Model = uuid.NewString(), c.Model
	// Today's model's own settings; another model may refuse them.
	req.Effort, req.Thinking = "", ""
	tctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	start := time.Now()
	resp, err := w.P.Providers.Complete(tctx, c.Provider, req)
	took := time.Since(start)
	kind := j.Role
	if kind == "" {
		kind = j.Kind
	}
	m := store.MediaComparison{MediaID: j.MediaID, Platform: j.Platform, Kind: kind, Provider: c.Provider, Model: c.Model,
		LatencyMS: took.Milliseconds(), PromptVersion: r.Prov.PromptVersion, TaxonomyVersion: r.Prov.TaxonomyVersion,
		ReferenceModel: r.Prov.Model, Reference: r.Result}
	// Read by a library, not by a model.
	m.Reference.QRCodes = nil
	switch {
	case ctx.Err() != nil:
		return "stopped", nil
	case err != nil && errors.Is(tctx.Err(), context.DeadlineExceeded):
		m.Outcome = store.CompareTimeout
	case err != nil:
		return "error", err
	case resp.Refused:
		m.Outcome = store.CompareRefused
	case resp.Truncated:
		m.Outcome = store.CompareCutShort
	default:
		res, _, err := prompt.ParseMedia(resp.Text, w.P.Taxonomy(), w.P.Entities())
		if err != nil {
			m.Outcome = store.CompareInvalid
			break
		}
		ownCards(j, &res)
		res.Topics = pipelineTopics(res.Topics, res.Entities)
		m.Outcome, m.Result = store.CompareOK, &res
	}
	saved, err := w.P.Store.SaveMediaComparison(ctx, m, c.MaxImages)
	if err != nil {
		return "error", err
	}
	if !saved {
		return "not_kept", nil
	}
	return m.Outcome, nil
}
