package pipeline

import (
	"context"
	"log/slog"
	"slices"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// Posts and their pictures and videos (analysis.media_context). A new post
// waits for them to be read; one that couldn't is read once more when they
// come, if they can change something; and one without a text of its own is
// read for the first time then.

// lateAtOnce is how many posts whose files came late one round looks at.
const lateAtOnce = 500

// EndMediaWaits lets the posts go whose files were read, or that waited long
// enough.
func (p *Pipeline) EndMediaWaits(ctx context.Context) error {
	counts, err := p.Store.EndMediaWaits(ctx)
	if err != nil {
		return err
	}
	for _, c := range counts {
		ametrics.PostWaits.WithLabelValues(c.Platform, c.What).Add(float64(c.N))
	}
	waiting, err := p.Store.MediaWaiting(ctx)
	if err != nil {
		return err
	}
	for kind, n := range waiting {
		ametrics.PostsWaitMedia.WithLabelValues(kind).Set(float64(n))
	}
	return nil
}

// ReadForMedia queues the posts whose files were read only after them: those
// without a text of their own, which weren't read at all, and of the others
// those the files can change, up to media_context.again_daily a day.
func (p *Pipeline) ReadForMedia(ctx context.Context) error {
	expired, err := p.Store.ExpireMediaWaits(ctx)
	if err != nil {
		return err
	}
	late := 0
	for _, c := range expired {
		what := "too_late"
		if c.What == "no_files" {
			what = c.What
		}
		late += int(c.N)
		ametrics.PostWaits.WithLabelValues(c.Platform, what).Add(float64(c.N))
	}
	first, again, same := 0, 0, 0
	c := p.Cfg.MediaContext
	if c.WithoutText {
		posts, err := p.Store.MediaCame(ctx, true, lateAtOnce)
		if err != nil {
			return err
		}
		for i := range posts {
			l := &posts[i]
			l.Read = nil
			ok, err := p.Store.ReadForMedia(ctx, l, p.Plan(&l.Item))
			if err != nil {
				return err
			}
			if ok {
				first++
				ametrics.PostWaits.WithLabelValues(l.Item.Platform, "first_read").Inc()
			}
		}
	}
	if c.AgainDaily > 0 {
		today, err := p.Store.ReadAgainSince(ctx, p.Store.DayStart(p.now()))
		if err != nil {
			return err
		}
		var posts []store.LateMedia
		if today < c.AgainDaily {
			if posts, err = p.Store.MediaCame(ctx, false, lateAtOnce); err != nil {
				return err
			}
		}
		var drop []string
		for i := range posts {
			l := &posts[i]
			if !mediaMatters(l) {
				drop = append(drop, l.Item.ContentID)
				ametrics.PostWaits.WithLabelValues(l.Item.Platform, "same").Inc()
				continue
			}
			if today+again >= c.AgainDaily {
				continue // tomorrow, if it is still near enough to its reading
			}
			pl := store.Plan{Route: core.RouteFor(&l.Item, p.Cfg.Grouping.PostShortChars), Lane: core.LaneBatch, Priority: core.PriorityBackground}
			ok, err := p.Store.ReadForMedia(ctx, l, pl)
			if err != nil {
				return err
			}
			if ok {
				again++
				ametrics.PostWaits.WithLabelValues(l.Item.Platform, "read_again").Inc()
			}
		}
		same = len(drop)
		if err := p.Store.DropMediaWaits(ctx, drop); err != nil {
			return err
		}
	}
	if first+again+same+late > 0 {
		slog.Info("analysis: posts whose pictures and videos were read after them", "without_text", first, "read_again", again, "nothing_new", same, "too_late", late)
	}
	return nil
}

// mediaMatters reports whether what was read in a post's files can change its
// reading: it says little itself, or they bring a mood, a name or a topic that
// the reading hasn't.
func mediaMatters(l *store.LateMedia) bool {
	says := func(m core.MediaResult) bool { return m.Description != "" || m.TextInImage != "" || m.Transcript != "" }
	if !slices.ContainsFunc(l.Files, says) {
		return false
	}
	if l.Read == nil || textnorm.OwnLetters(l.Item.Text) < LittleText {
		return true
	}
	names := nameKeys(l.Read)
	for _, m := range l.Files {
		if m.Sentiment != "" && m.Sentiment != core.SentimentNeutral && m.Sentiment != l.Read.Sentiment {
			return true
		}
		if slices.ContainsFunc(m.Entities, func(e core.Entity) bool { return !slices.Contains(names, NameKey(e)) }) ||
			slices.ContainsFunc(m.Topics, func(t string) bool { return t != "other" && !slices.Contains(l.Read.Topics, t) }) {
			return true
		}
	}
	return false
}

// countMedia counts a reading by whether it was given something of its post's
// pictures and videos.
func countMedia(it *core.Item, files int16) {
	kind, media := "comment", "without"
	if it.Kind == core.KindPost {
		kind = "post"
	}
	if files > 0 {
		media = "with"
	}
	ametrics.ReadWithMedia.WithLabelValues(it.Platform, kind, media).Inc()
}
