package media

import (
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// ownCards drops a screenshot or a news card found in a profile picture, a
// banner or a video's thumbnail: they are asked about with the same words
// as every image, but only a post's or a comment's own picture is one.
func ownCards(j core.MediaJob, r *core.MediaResult) {
	if accountPicture(j) || j.Role == "thumbnail" || j.Kind == "thumbnail" {
		r.Screenshot, r.NewsCard = nil, nil
	}
}

// accountPicture reports an account's own picture: a profile picture or a
// banner.
func accountPicture(j core.MediaJob) bool {
	for _, s := range []string{j.Role, j.Kind} {
		switch s {
		case "profile_picture", "profile_pic", "banner":
			return true
		}
	}
	return false
}

// countCards counts what was found by kind, and the values that failed a
// check by field, never what they say.
func countCards(route string, r *core.MediaResult, dropped []string) {
	if r.Screenshot != nil {
		ametrics.Screenshots.WithLabelValues(r.Screenshot.Kind).Inc()
	}
	if r.NewsCard != nil {
		ametrics.NewsCards.WithLabelValues(r.NewsCard.Kind).Inc()
	}
	for _, f := range dropped {
		ametrics.Repairs.WithLabelValues(route, "dropped_"+f).Inc()
	}
}
