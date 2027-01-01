package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// A file that can't be fetched loses a try, as any other failure, and after
// media.max_tries (about 15 minutes) it is given up. That is right for one
// broken file and wrong for a storage that is switched off or restarts: then
// every file would be given up. So while the storage answers for no file at
// all, none loses a try.
const (
	// storageRecent: a storage that answered for some file within this time
	// is up, and the file it can't give is that file's own trouble.
	storageRecent = time.Minute
	// storageRetry is how long a file waits that the storage couldn't give.
	storageRetry = time.Minute
)

// storagePause is how long no file is claimed once the storage doesn't
// answer: asking for each file in the queue would only push them all back.
var storagePause = 30 * time.Second

// errStorageDown: the storage answers for no file just now.
var errStorageDown = errors.New("media: the object storage is down")

// storageState is what the workers of a process know about the storage.
type storageState struct {
	answered atomic.Int64 // when it last answered (Unix nanoseconds)
	until    atomic.Int64 // no file is claimed before this
	down     atomic.Bool  // to say it once
}

// fetch fetches a job's file. The error is errStorageDown (and ErrStorage)
// when the storage doesn't answer, and hasn't for a while for any file.
func (w *Worker) fetch(ctx context.Context, j core.MediaJob, maxBytes int64, dst io.Writer) error {
	_, err := w.Objects.Fetch(ctx, j.Bucket, j.Key, maxBytes, dst)
	s, now := &w.storage, time.Now()
	if !errors.Is(err, ErrStorage) {
		s.answered.Store(now.UnixNano())
		if s.down.Swap(false) {
			slog.Info("analysis: the object storage answers again")
		}
		return err
	}
	if ctx.Err() != nil || now.Sub(time.Unix(0, s.answered.Load())) < storageRecent {
		return err
	}
	s.until.Store(now.Add(storagePause).UnixNano())
	if !s.down.Swap(true) {
		slog.Warn("analysis: the object storage doesn't answer; files wait, and none loses a try", "err", err)
	}
	return fmt.Errorf("%w: %w", errStorageDown, err)
}

// storagePaused reports whether files wait for the storage to answer again.
func (w *Worker) storagePaused() bool { return time.Now().UnixNano() < w.storage.until.Load() }
