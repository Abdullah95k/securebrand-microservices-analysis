package curate

import (
	"context"
	"log/slog"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
)

// Rest counts the topics that few of the newer texts carry and, with
// analysis.topics.rest.apply, takes them off the list until enough new texts
// propose them: the whole list goes along with every request, so each topic on
// it costs money every day. When little was read, few is less, so none rests
// for a time in which nothing came in.
func (c *Curator) Rest(ctx context.Context) error {
	since := time.Now().Add(-c.Cfg.Rest.After)
	u, err := c.Store.TopicsUse(ctx, since, c.Cfg.Rest.MinShare)
	if err != nil {
		return err
	}
	ids, uses := u.Below(c.Cfg.Rest.MinShare)
	slog.Info("analysis: topics that few texts carry", "topics", len(ids), "uses", uses, "read", u.Read, "apply", c.Cfg.Rest.Apply)
	if c.Cfg.Rest.Apply && len(ids) > 0 {
		version, n, err := c.Store.RestTopics(ctx, ids, since)
		if err != nil {
			return err
		}
		slog.Info("analysis: topics rest", "topics", n, "version", version)
		ids = ids[n:]
	}
	ametrics.Topics.WithLabelValues("little_used").Set(float64(len(ids)))
	return nil
}
