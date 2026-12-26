package media

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// Commenters' profile pictures (the owner's D-097): checked for faces only,
// within a day's cap. When more come than it lets through before their files
// are deleted, analysis.faces.avatar_first chooses whose go first (the owner,
// 26 Dec 2026: regular commenters first).

// avatarWait: a commenter's picture has no room in the day's cap
// (analysis.faces.avatar_daily_cap) now; it waits For, without losing a try.
type avatarWait struct{ For time.Duration }

func (e *avatarWait) Error() string {
	return "media: no room now for a commenter's picture in the day's cap"
}

// Why a commenter's picture uses the cap first, or doesn't.
const (
	whoNamed    = "named"    // our team named a person in this account's own picture
	whoFollowed = "followed" // in a client's list
	whoUnknown  = "unknown"  // no comment of this account here: it may be a new page
	whoOften    = "often"    // enough comments, or on enough pages
	whoOther    = "other"
)

// commenter is a picture's place in the choice. Its zero value: the choice
// is off, and every picture has the same.
type commenter struct {
	group           string
	comments, pages int
}

// first reports whether the picture may use all of the day's cap.
func (c commenter) first() bool { return c.group != whoOther }

// always reports whether it is checked even over the cap: the few people
// our team or a client asked about.
func (c commenter) always() bool { return c.group == whoNamed || c.group == whoFollowed }

// countTo is the number of comments that are told apart in the counts.
const countTo = 10

// commenter looks up whose picture this is; the zero value with
// analysis.faces.avatar_first off.
func (w *Worker) commenter(ctx context.Context, j core.MediaJob) (commenter, error) {
	cfg := w.P.Cfg.Faces.AvatarFirst
	if !cfg.Enabled {
		return commenter{}, nil
	}
	a, err := w.P.Store.Commenter(ctx, j.SourceID, max(countTo, cfg.Comments))
	if err != nil {
		return commenter{}, err
	}
	c := commenter{group: whoOther, comments: a.Comments, pages: a.Pages}
	switch {
	case a.Named:
		c.group = whoNamed
	case a.Followed:
		c.group = whoFollowed
	case a.Comments == 0:
		c.group = whoUnknown
	case a.Comments >= cfg.Comments || a.Pages >= cfg.Pages:
		c.group = whoOften
	}
	return c, nil
}

// count counts a commenter once their picture's turn is decided.
func (c commenter) count() {
	if c.group != "" {
		ametrics.FaceAvatarPeople.WithLabelValues(c.group, someOf(c.comments), pagesOf(c.pages)).Inc()
	}
}

// someOf is a number of comments as counted.
func someOf(n int) string {
	switch {
	case n >= countTo:
		return "10+"
	case n >= 5:
		return "5-9"
	case n >= 3:
		return "3-4"
	}
	return strconv.Itoa(n)
}

// pagesOf is a number of pages as counted.
func pagesOf(n int) string {
	if n >= 3 {
		return "3+"
	}
	return strconv.Itoa(n)
}

// avatarLimit is how many pictures may have been checked today for this one
// to be checked now. Those that go first may use the whole cap at any time;
// the others only fill it evenly over the day, so whatever the first take
// ahead of that is taken from the others.
func avatarLimit(dailyCap int, c commenter, day, now time.Time) int {
	switch {
	case c.always():
		return math.MaxInt32
	case c.first():
		return dailyCap
	}
	return int(float64(dailyCap) * min(max(now.Sub(day).Hours()/24, 0), 1))
}

// otherWait is how long a picture that doesn't go first waits before it is
// looked at again: a day, so that each is looked at only a few times in the
// 72 hours a file has, but at most until its last moment.
const otherWait = 24 * time.Hour

// avatarFaces looks for the faces of a commenter's profile picture (the
// owner's D-097), within analysis.faces.avatar_daily_cap pictures sent a
// day (0: none). A picture looked at before (the same SHA-256: a default
// avatar, say) is only linked, and uses none of the cap. Without room it
// waits (*avatarWait): for the next day, or as one of the others of
// analysis.faces.avatar_first up to a day; unless its deadline is near:
// then it goes on without its faces. errFacesUnavailable gives its slot
// back.
func (w *Worker) avatarFaces(ctx context.Context, j core.MediaJob) error {
	limit := w.P.Cfg.Faces.AvatarDailyCap
	if limit <= 0 {
		return nil
	}
	if known, err := w.facesKnown(ctx, j); err != nil {
		return fmt.Errorf("%w: %w", errFacesUnavailable, err)
	} else if known {
		ametrics.FaceAvatars.WithLabelValues("reused").Inc()
		return nil
	}
	who, err := w.commenter(ctx, j)
	if err != nil {
		return fmt.Errorf("%w: %w", errFacesUnavailable, err)
	}
	now := time.Now()
	day := w.P.Store.DayStart(now)
	apply := w.P.Cfg.Faces.AvatarFirst.Apply
	if apply {
		limit = avatarLimit(limit, who, day, now)
	}
	ok, err := w.P.Store.FaceAvatarSlot(ctx, now, limit)
	if err != nil {
		return fmt.Errorf("%w: %w", errFacesUnavailable, err)
	}
	if !ok {
		wait, waits, gone := day.AddDate(0, 0, 1).Sub(now)+time.Minute, "capped", "dropped"
		if apply && !who.first() {
			wait, waits, gone = min(otherWait, w.facesWait(j)), "later", "left_out"
		}
		if w.facesCanWait(j) {
			ametrics.FaceAvatars.WithLabelValues(waits).Inc()
			return &avatarWait{For: wait}
		}
		ametrics.FaceAvatars.WithLabelValues(gone).Inc()
		who.count()
		return nil
	}
	if err := w.facesOnly(ctx, j); err != nil {
		if uerr := w.P.Store.FaceAvatarUnslot(context.WithoutCancel(ctx), now); uerr != nil {
			slog.Warn("analysis: a commenter's picture slot not given back", "err", uerr)
		}
		return err
	}
	ametrics.FaceAvatars.WithLabelValues("checked").Inc()
	who.count()
	if face, err := w.P.Store.HasFace(ctx, j.MediaID); err != nil {
		slog.Warn("analysis: a commenter's picture not counted by its faces", "err", err)
	} else if face {
		ametrics.FaceAvatarFaces.WithLabelValues("kept").Inc()
	} else {
		ametrics.FaceAvatarFaces.WithLabelValues("none").Inc()
	}
	return nil
}
