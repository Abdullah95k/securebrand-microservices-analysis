package app

import (
	"context"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ingest"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// trackedBrands ties the brands the portal follows
// (portal.tracked_brands.v1) to entities, and answers them.
func (a *App) trackedBrands(ctx context.Context) error {
	c, err := ingest.NewTrackedBrands(a.Kafka, a.Cfg.Analysis.Brands.ConsumerGroup, a.Store, a.RefreshEntities)
	if err != nil {
		return err
	}
	return c.Run(ctx)
}

// trackedBrandsTotals counts the brands by state, every minute.
func (a *App) trackedBrandsTotals(ctx context.Context) error {
	return Every(ctx, "tracked-brands", time.Minute, func(ctx context.Context) error {
		n, err := a.Store.BrandStates(ctx)
		if err != nil {
			return err
		}
		for _, state := range store.BrandStateNames {
			ametrics.Brands.WithLabelValues(state).Set(float64(n[state]))
		}
		return nil
	})
}
