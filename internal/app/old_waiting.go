package app

import (
	"context"
	"fmt"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/holds"
)

// keptWaiting gives what says which old comments stay on the list
// (analysis.comments.old_waiting), by the lists as they are now: it reads them
// itself, as this process may have no other use for them. nil while the
// portal's names haven't come. Nothing of the lists is logged.
func (a *App) keptWaiting(ctx context.Context) (holds.Kept, error) {
	if err := a.RefreshEntities(ctx); err != nil {
		return nil, err
	}
	terms, err := a.Store.CandidateKeywords(ctx)
	if err != nil {
		return nil, fmt.Errorf("old comments waiting: %w", err)
	}
	a.Pipeline.SetBrandKeywords(terms)
	names, err := a.Store.NameSetState(ctx)
	if err == nil {
		err = a.loadNames(ctx, names)
	}
	if err != nil {
		return nil, fmt.Errorf("old comments waiting: %w", err)
	}
	if a.Pipeline.Names() == nil {
		return nil, nil
	}
	ids, err := a.Pipeline.FollowedPages(ctx)
	if err != nil {
		return nil, err
	}
	pages := make(map[string]bool, len(ids))
	for _, id := range ids {
		pages[id] = true
	}
	return func(it *core.Item) (page, named bool) {
		return pages[it.SourceID] || pages[it.ThreadID] || it.ReadReason == core.ReadHot,
			it.ReadReason == core.ReadBrand || a.Pipeline.NamesFollowed(it.Text)
	}, nil
}
