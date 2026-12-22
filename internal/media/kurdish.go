package media

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/dialect"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// No speech model here knows Kurdish: told that a Sorani video is Arabic,
// it writes Arabic-looking text that nobody said. Such a video is told from
// what is already known, before its sound is read: the post's own text,
// else the account's latest posts.

const (
	// kurdishText is how many letters a post needs for its text to decide.
	kurdishText = 15
	// Of an account's latest posts, more than half must be Kurdish, and at
	// least kurdishPosts of them must have a language.
	kurdishRecent = 20
	kurdishPosts  = 5
	// kurdishKept is how long an account's answer is remembered.
	kurdishKept = time.Hour
)

// kurdishAccounts remembers which accounts write mostly Kurdish.
type kurdishAccounts struct {
	mu   sync.Mutex
	seen map[string]kurdishAccount
}

type kurdishAccount struct {
	kurdish bool
	until   time.Time
}

func isKurdish(lang string) bool { return lang == dialect.Sorani || lang == dialect.Kurmanji }

// kurdish tells what says that the video's speech is probably Kurdish:
// "post", "account", or "" when nothing does.
func (w *Worker) kurdish(ctx context.Context, j core.MediaJob, owner store.Owner) string {
	lang, _ := dialect.Language(owner.Text)
	if isKurdish(lang) {
		return "post"
	}
	if dialect.Letters(owner.Text) >= kurdishText || j.SourceID == "" {
		return ""
	}
	a := &w.kurdishBy
	a.mu.Lock()
	known, ok := a.seen[j.SourceID]
	a.mu.Unlock()
	if !ok || time.Now().After(known.until) {
		kurdish, posts, err := w.P.Store.KurdishPosts(ctx, j.SourceID, kurdishRecent)
		if err != nil {
			// Only a hint: the video is analysed as any other.
			slog.Warn("analysis: an account's usual language couldn't be read", "err", err)
			return ""
		}
		known = kurdishAccount{kurdish: posts >= kurdishPosts && 2*kurdish > posts, until: time.Now().Add(kurdishKept)}
		a.mu.Lock()
		if a.seen == nil || len(a.seen) >= 10000 {
			a.seen = map[string]kurdishAccount{}
		}
		a.seen[j.SourceID] = known
		a.mu.Unlock()
	}
	if known.kurdish {
		return "account"
	}
	return ""
}
