package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/dialect"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// loadDialect sets the local detector up for the ingest role (owner D-101,
// L2b): the kept model analysis.dialect.model_id. A model that's missing,
// over max_model_mib or unreadable isn't loaded: the rows are then
// labelled without one (languages by their letters, Arabic as "ar") and
// the log says why. A database error stops the role, so a restart tries
// again.
func loadDialect(ctx context.Context, st *store.Store, c config.AnalysisDialect) (*dialect.Detector, error) {
	d := &dialect.Detector{MinConfidence: c.MinConfidence}
	ametrics.DialectModelID.Set(0)
	ametrics.DialectModelBytes.Set(0)
	if c.ModelID == 0 {
		slog.Info("analysis: comments labelled without a dialect model (analysis.dialect.model_id 0)")
		return d, nil
	}
	size, err := st.DialectModelSize(ctx, c.ModelID)
	if errors.Is(err, store.ErrNoDialectModel) {
		slog.Error("analysis: dialect model not found; comments labelled without one", "model_id", c.ModelID)
		return d, nil
	}
	if err != nil {
		return nil, fmt.Errorf("dialect model %d: %w", c.ModelID, err)
	}
	if size > int64(c.MaxModelMiB)<<20 {
		slog.Error("analysis: dialect model over analysis.dialect.max_model_mib; comments labelled without one",
			"model_id", c.ModelID, "bytes", size, "max_model_mib", c.MaxModelMiB)
		return d, nil
	}
	m, err := st.DialectModelByID(ctx, c.ModelID)
	if err != nil {
		return nil, fmt.Errorf("dialect model %d: %w", c.ModelID, err)
	}
	model, err := dialect.Decode(m.Model)
	if err != nil {
		slog.Error("analysis: dialect model unreadable; comments labelled without one", "model_id", c.ModelID, "err", err)
		return d, nil
	}
	d.Model = model
	ametrics.DialectModelID.Set(float64(c.ModelID))
	ametrics.DialectModelBytes.Set(float64(model.Bytes()))
	slog.Info("analysis: dialect model loaded", "model_id", c.ModelID, "classes", len(model.Classes),
		"features", model.Features(), "bytes", model.Bytes(), "min_confidence", c.MinConfidence)
	return d, nil
}

// dialectLabel labels a comment's text as a number of
// analysis.language_values, timing it.
func dialectLabel(d *dialect.Detector) func(string) int16 {
	return func(text string) int16 {
		start := time.Now()
		code := dialect.Code(d.Detect(text).Value())
		ametrics.DialectSeconds.WithLabelValues().Add(time.Since(start).Seconds())
		return code
	}
}
