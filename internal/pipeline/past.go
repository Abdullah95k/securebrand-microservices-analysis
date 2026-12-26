package pipeline

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// A sweep walks through everything that waits, a page at a time, with a
// pause between, so the live queue is barely touched. A page's items are
// leased while they take their reading.
const (
	pastPage  = 500
	pastPause = 50 * time.Millisecond
	pastLease = 2 * time.Minute
)

// PastToday is what a past reading must have been made with: today's
// questions, and a model a text route uses today.
func PastToday(routes map[string]config.Route) store.PastToday {
	t := store.PastToday{Prompt: prompt.PromptVersion, Schema: prompt.SchemaVersion}
	for _, name := range []string{core.RouteComment, core.RoutePost, core.RouteEscalation} {
		for _, m := range []string{routes[name].Model, routes[name].FallbackModel} {
			if m != "" && !slices.Contains(t.Models, m) {
				t.Models = append(t.Models, m)
			}
		}
	}
	return t
}

// TakePast gives those of the items ids that wait to be read for the first
// time the past reading of the same input, if there is one: stored as the
// AI's answer of then, marked as taken over, not published, and no longer
// waiting. No escalation or audit follows: what was worth one had it then.
func (p *Pipeline) TakePast(ctx context.Context, ids []string) error {
	for len(ids) > 0 {
		n := min(len(ids), pastPage)
		if err := p.takePast(ctx, ids[:n]); err != nil {
			return err
		}
		ids = ids[n:]
	}
	return nil
}

func (p *Pipeline) takePast(ctx context.Context, ids []string) error {
	items, err := p.Store.ClaimPast(ctx, ids, PastToday(p.Cfg.Routes), pastLease)
	if err != nil || len(items) == 0 {
		return err
	}
	moves, err := p.Store.TopicMoves(ctx)
	if err != nil {
		return err
	}
	byKind := map[string][]store.ItemResult{}
	for _, it := range items {
		r := it.Reading
		p.relink(&r.Result, moves)
		kind := core.KindComment // a reply is one
		if it.Item.Kind == core.KindPost {
			kind = core.KindPost
		}
		byKind[kind] = append(byKind[kind], store.ItemResult{Item: it.Item, Route: r.Route, InputHash: r.InputHash,
			Result: r.Result, Prov: r.Prov, Taken: &store.Taken{From: store.PastArchive, QueueRoutes: it.QueueRoutes}})
	}
	for kind, rs := range byKind {
		st, err := p.Store.WriteResults(ctx, rs, store.RequestOutcome{})
		if err != nil {
			return err
		}
		ametrics.PastTaken.WithLabelValues(kind, "taken").Add(float64(st.Written))
		ametrics.PastTaken.WithLabelValues(kind, "stale").Add(float64(st.Stale + st.Duplicate))
		p.candidates(ctx, rs)
	}
	return nil
}

// relink puts a past reading's entities and topics on today's lists: an
// entity that was merged or is known by its name gets today's ID, one that
// isn't known any more keeps its name alone, and its "@" topic goes with it;
// a merged topic becomes the one it went into, a rejected one is dropped, and
// one this database never had stays.
func (p *Pipeline) relink(r *core.Result, moves map[string]string) {
	reg := p.Entities()
	for i := range r.Entities {
		r.Entities[i].ID = reg.Link(r.Entities[i].ID, r.Entities[i].Name)
	}
	var topics []string
	for _, t := range r.Topics {
		if strings.HasPrefix(t, "@") {
			continue
		}
		if into, moved := moves[t]; moved {
			if into == "" {
				continue
			}
			t = into
		}
		topics = addTopics(topics, t)
	}
	r.Topics = addTopics(topics, EntityTopics(r.Entities)...)
}

// SweepPast walks through all that waits for the AI and counts what the
// past readings hold for it; with analysis.past_readings.apply the items
// take theirs. Two sweeps at once do no harm.
func (p *Pipeline) SweepPast(ctx context.Context) error {
	var posts, comments store.PastCount
	today := PastToday(p.Cfg.Routes)
	for after := ""; ; {
		ids, err := p.Store.WaitingIDs(ctx, after, pastPage)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			break
		}
		po, co, err := p.Store.CountPast(ctx, ids, today)
		if err != nil {
			return err
		}
		if p.Cfg.Past.Apply && po.Same+co.Same > 0 {
			if err := p.TakePast(ctx, ids); err != nil {
				return err
			}
			po, co, err = p.Store.CountPast(ctx, ids, today)
			if err != nil {
				return err
			}
		}
		posts.Add(po)
		comments.Add(co)
		after = ids[len(ids)-1]
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pastPause):
		}
	}
	for kind, c := range map[string]store.PastCount{core.KindPost: posts, core.KindComment: comments} {
		for reading, n := range map[string]int{"same": c.Same, "changed": c.Changed, "other": c.Other, "none": c.None} {
			ametrics.PastWaiting.WithLabelValues(kind, reading).Set(float64(n))
		}
	}
	slog.Info("analysis: past readings, what waits", "posts_same", posts.Same, "posts_changed", posts.Changed, "posts_other", posts.Other,
		"posts_none", posts.None, "comments_same", comments.Same, "comments_changed", comments.Changed, "comments_other", comments.Other,
		"comments_none", comments.None, "apply", p.Cfg.Past.Apply)
	return nil
}
