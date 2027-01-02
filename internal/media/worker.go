package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"log/slog"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/run"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/s3x"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/registry"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/qr"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/speech"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// Objects reads media files.
type Objects interface {
	// Fetch streams an object into dst, at most maxBytes (ErrTooLarge
	// beyond; ErrGone when it no longer exists; ErrStorage when the storage
	// itself doesn't answer). Nothing is held in memory:
	// videos go to a temporary file, images to a buffer bounded by
	// analysis.media.image_max_bytes.
	Fetch(ctx context.Context, bucket, key string, maxBytes int64, dst io.Writer) (int64, error)
}

// ErrGone means the file no longer exists (deleted after its TTL).
var ErrGone = errors.New("media: object not found")

// ErrTooLarge means the file exceeds analysis.media.max_bytes (videos) or
// image_max_bytes and image_max_pixels (images).
var ErrTooLarge = errors.New("media: object too large")

// ErrStorage means the storage couldn't be asked, or couldn't answer.
var ErrStorage = errors.New("media: the object storage doesn't answer")

// MinioObjects reads from S3-compatible storage.
type MinioObjects struct{ Client *minio.Client }

// Fetch streams an object into dst, up to maxBytes.
func (m MinioObjects) Fetch(ctx context.Context, bucket, key string, maxBytes int64, dst io.Writer) (int64, error) {
	obj, err := m.Client.GetObject(ctx, bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return 0, err
	}
	defer func() { _ = obj.Close() }()
	src := &source{Reader: obj}
	n, err := CopyLimited(dst, src, maxBytes)
	switch {
	case src.err == nil: // read well; err, if any, is dst's
		return n, err
	case minio.ToErrorResponse(src.err).Code == minio.NoSuchKey:
		return n, ErrGone
	case s3x.Unanswered(src.err):
		return n, fmt.Errorf("%w: %w", ErrStorage, src.err)
	}
	return n, src.err
}

// source is a reader that keeps its own error, so that it isn't taken for
// one of writing what was read (a full disk, say).
type source struct {
	io.Reader
	err error
}

func (s *source) Read(p []byte) (int, error) {
	n, err := s.Reader.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		s.err = err
	}
	return n, err
}

// CopyLimited copies src into dst through a small fixed buffer, at most
// maxBytes; a source longer than that is ErrTooLarge (after maxBytes+1
// bytes, never more).
func CopyLimited(dst io.Writer, src io.Reader, maxBytes int64) (int64, error) {
	n, err := io.Copy(dst, io.LimitReader(src, maxBytes+1))
	if err != nil {
		return n, err
	}
	if n > maxBytes {
		return n, ErrTooLarge
	}
	return n, nil
}

// Worker analyses media jobs.
type Worker struct {
	P       *pipeline.Pipeline
	Objects Objects
	Cfg     config.AnalysisMedia
	kinds   map[string]bool
	once    sync.Once
	// stt holds a slot per transcription allowed at once
	// (analysis.media.video.stt_concurrency), sttVideos one per video on its
	// way through it: those and stt_ahead more, made ready meanwhile.
	stt       chan struct{}
	sttVideos chan struct{}
	sttOnce   sync.Once
	kurdishBy kurdishAccounts
	// claims counts this process's claims, for deadline_share's turns.
	claims atomic.Uint64
	// turns counts its claims of new files, which the platforms take in
	// turn; platforms are those with pending files, read every minute.
	turns atomic.Uint64
	// accountTurns counts those of accounts' own pictures; before postsAfter
	// (Unix nanoseconds) those go first (postsQuiet).
	accountTurns atomic.Uint64
	postsAfter   atomic.Int64
	platforms    []string
	platformsAt  time.Time
	platformsMu  sync.Mutex
	// comparing is held while a second model reads a picture,
	// comparingSpeech while one hears a video; compares are both
	// (compare.go, speechcompare.go).
	comparing       sync.Mutex
	comparingSpeech sync.Mutex
	compares        sync.WaitGroup
	// Faces and Crops: the face server and the crops' bucket (REQ-028);
	// faces are looked for when both are set (analysis.faces.enabled with
	// a bucket, and analysis.faces in Postgres).
	Faces FaceFinder
	Crops Crops
	// batches holds the batch of old posts' pictures being filled (batch.go).
	batches batches
	// storage: whether the object storage answers (storage.go).
	storage storageState
	// inHand holds the SHA-256 of each file this process reads now (take).
	inHand sync.Map
}

// errSTTBusy: every speech-to-text slot is taken; the video goes back to
// the queue for analysis.media.video.stt_retry_after.
var errSTTBusy = errors.New("media: speech-to-text busy")

// providerRetryAfter is how long a file waits when the provider's circuit
// is open: about the circuit's first cooldown.
const providerRetryAfter = 2 * time.Minute

// creditHold is how long a file waits when the provider's account has no
// credit: long enough, as facesHold, that files whose faces are still to be
// looked for get their turn meanwhile.
const creditHold = 30 * time.Minute

// notReadYetRetry and notReadYetMargin: an image in a known format this
// service can't read yet (ErrNotReadYet: HEIC, AVIF...) goes back for
// notReadYetRetry without losing a try, while its deadline is more than
// notReadYetMargin away (or, without one, for two days after it arrived),
// so it can still be analysed once the format is read; then it fails for
// good as before, ahead of its deadline (13 Nov: about 67 an hour).
const (
	notReadYetRetry  = 6 * time.Hour
	notReadYetMargin = 18 * time.Hour
)

// canWait reports whether an image not read yet may go back to wait.
func canWait(j core.MediaJob) bool {
	if j.DeleteAfter.IsZero() {
		return !j.ReceivedAt.IsZero() && time.Since(j.ReceivedAt) < 48*time.Hour
	}
	return time.Until(j.DeleteAfter) > notReadYetMargin
}

// ownerWait: the file's post (or comment) isn't stored yet; the job waits
// for it in the queue (analysis.media.owner_wait), at most until Until.
type ownerWait struct {
	Until time.Time
	// Choice: it is there for a picture on a comment that isn't chosen for
	// reading yet (waitForChoice).
	Choice bool
}

func (e *ownerWait) Error() string { return "media: waiting for its post" }

// historyRetryAfter is how long an old post's file waits when history has
// used its share of the cap (analysis.history.budget_share): it can go on
// only the next day, or once a cap is raised, and there can be tens of
// thousands of them, so each looks again rarely.
const historyRetryAfter = time.Hour

// errHistory: the file belongs to an old post or comment, and history has
// used its share of the route's cap for today.
var errHistory = errors.New("media: history waits, its share of the budget is used")

// errOld: the file belongs to an old post or comment, and wasn't marked yet:
// it is marked, and goes after the files of new ones.
var errOld = errors.New("media: an old post's file, behind the new ones")

// isHistory reports whether a file is an old post's or comment's: published
// more than history.after before the file was announced. A file whose post's
// time isn't known, and an account's own picture, are not.
func (w *Worker) isHistory(j core.MediaJob, owner store.Owner) bool {
	return core.IsHistory(owner.Published(), j.ReceivedAt, w.P.Cfg.History.After)
}

// historyWaits reports whether a file waits as history: it is an old post's
// or comment's, and the route's spend has reached history's share.
func (w *Worker) historyWaits(ctx context.Context, route string, j core.MediaJob, owner store.Owner) (bool, error) {
	if !w.isHistory(j, owner) {
		return false, nil
	}
	return w.P.Budget.HistoryWaits(ctx, route)
}

// deleted reports whether a file past its deadline is gone from storage.
// Without asking, one that waits for the budget would come back every hour
// for good: its collector deletes it, and not every collector says so.
func (w *Worker) deleted(ctx context.Context, j core.MediaJob) bool {
	if j.DeleteAfter.IsZero() || time.Now().Before(j.DeleteAfter) {
		return false
	}
	return errors.Is(w.fetch(ctx, j, 1, io.Discard), ErrGone)
}

// accountWait is how much longer a picture of an account with no stored item
// waits before it is skipped (media.monitored_wait after it arrived): a
// followed account's own picture can come before its first post is stored,
// and once acknowledged its file is deleted. 0: it is skipped now.
func (w *Worker) accountWait(j core.MediaJob) time.Duration {
	if w.Cfg.MonitoredWait <= 0 || j.ReceivedAt.IsZero() {
		return 0
	}
	until := j.ReceivedAt.Add(w.Cfg.MonitoredWait)
	if !j.DeleteAfter.IsZero() && j.DeleteAfter.Before(until) {
		return 0
	}
	return max(time.Until(until), 0)
}

// serverError: the speech-to-text server answered with an HTTP 5xx (it was
// reached, but couldn't transcribe).
func serverError(err error) bool {
	var perr *provider.Error
	return errors.As(err, &perr) && perr.Status >= 500
}

// ownerRecheck caps one wait for a post: a job whose wake was missed (a
// failed wake, or a race with the ingest that stored the post) looks again
// this often rather than only at the end of its wait.
const ownerRecheck = 6 * time.Hour

// waitForOwner returns the wait when the job's owner item isn't stored and
// the job may still wait for it: until owner_wait after it arrived or
// owner_margin before its deadline, whichever is first. Nil: it goes ahead.
//
// A comment outside the comment sample (analysis.comments.sample_share) is
// counted, not stored, so its files don't wait for it: they are analysed
// without its text.
func (w *Worker) waitForOwner(j core.MediaJob, owner store.Owner) error {
	if owner.Stored || j.OwnerContentID == "" || w.Cfg.OwnerWait <= 0 || !storedKind(j.OwnerContentID) {
		return nil
	}
	if isComment(j.OwnerContentID) && !core.InSample(j.OwnerContentID, w.commentShare()) {
		return nil
	}
	if until := w.waitUntil(j, w.Cfg.OwnerWait); time.Now().Before(until) {
		return &ownerWait{Until: until}
	}
	return nil
}

// waitUntil is when a file has waited long enough for its owner: d after it
// arrived or owner_margin before its deadline, whichever is first.
func (w *Worker) waitUntil(j core.MediaJob, d time.Duration) time.Time {
	arrived := j.ReceivedAt
	if arrived.IsZero() {
		arrived = time.Now()
	}
	until := arrived.Add(d)
	if !j.DeleteAfter.IsZero() {
		if d := j.DeleteAfter.Add(-w.Cfg.OwnerMargin); d.Before(until) {
			until = d
		}
	}
	return until
}

// onlyIfChosen reports whether a file is a picture on a comment that is read
// only when its comment is chosen for reading (media.chosen_comments).
func (w *Worker) onlyIfChosen(j core.MediaJob) bool {
	c := w.Cfg.ChosenComments
	return c.Enabled && !j.IsVideo() && isComment(j.OwnerContentID) && slices.Contains(c.Platforms, j.Platform)
}

// waitForChoice returns the wait of such a picture while its comment isn't
// stored, so not chosen: for a comment of the sample as long as for any owner
// (it comes, or waits for room in the queue), for any other
// chosen_comments.wait. Nil: it has waited, and is skipped.
func (w *Worker) waitForChoice(j core.MediaJob) error {
	d := w.Cfg.ChosenComments.Wait
	if core.InSample(j.OwnerContentID, w.commentShare()) {
		d = max(d, w.Cfg.OwnerWait)
	}
	if until := w.waitUntil(j, d); time.Now().Before(until) {
		return &ownerWait{Until: until, Choice: true}
	}
	return nil
}

// nearDeadline reports whether a video's deadline is within
// media.video.frames_only_within, so it goes ahead without speech-to-text
// rather than wait for a slot and expire.
func (w *Worker) nearDeadline(j core.MediaJob) bool {
	d := w.Cfg.Video.FramesOnlyWithin
	return d > 0 && !j.DeleteAfter.IsZero() && time.Until(j.DeleteAfter) < d
}

// monitoredOnly reports whether a file's role is analysed only for
// monitored accounts (media.monitored_roles), whichever topic announced it:
// since 20 December 2026 fbs announces commenters' profile pictures on
// fb.media.ready.v1, next to its pages' own (the owner's D-097: they get no
// paid description).
func (w *Worker) monitoredOnly(j core.MediaJob) bool {
	for _, r := range w.Cfg.MonitoredRoles {
		if r == j.Role {
			return true
		}
	}
	return false
}

// storedKind reports whether items of a content ID's kind are stored here
// (posts and comments), so a file can wait for its owner; an account's,
// audio's or playlist's files have no stored owner to wait for.
func storedKind(id string) bool {
	_, rest, ok := strings.Cut(id, ":")
	return ok && (strings.HasPrefix(rest, "post:") || strings.HasPrefix(rest, "comment:"))
}

// isComment reports whether a content ID names a comment
// ("tt:comment:123").
func isComment(id string) bool {
	_, rest, ok := strings.Cut(id, ":")
	return ok && strings.HasPrefix(rest, "comment:")
}

// commentShare is the comment sample's share (1 when unset: every comment
// stored).
func (w *Worker) commentShare() float64 {
	if s := w.P.Store.CommentShare; s > 0 {
		return s
	}
	return 1
}

// sttSlot takes a place for a video that needs a transcription, waiting at
// most stt_wait. The returned func gives it back, once: when its sound has
// been heard, not when all of the video is done (before 30 Dec it was held
// through the paid call too, so with one speech server the videos went one
// after the other).
func (w *Worker) sttSlot(ctx context.Context) (func(), error) {
	w.sttInit()
	t := time.NewTimer(w.Cfg.Video.STTWait)
	defer t.Stop()
	select {
	case w.sttVideos <- struct{}{}:
		return sync.OnceFunc(func() { <-w.sttVideos }), nil
	case <-t.C:
		return nil, errSTTBusy
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (w *Worker) sttInit() {
	w.sttOnce.Do(func() {
		n := max(w.Cfg.Video.STTConcurrency, 1)
		w.stt, w.sttVideos = make(chan struct{}, n), make(chan struct{}, n+max(w.Cfg.Video.STTAhead, 0))
	})
}

// sttTurn waits until a speech-to-text server is free for a video that has
// its place (sttSlot): the few before it are heard first. After a third of
// the lease it goes back to the queue, long before another worker takes it.
func (w *Worker) sttTurn(ctx context.Context) (func(), error) {
	w.sttInit()
	t := time.NewTimer(max(w.Cfg.Lease/3, w.Cfg.Video.STTWait))
	defer t.Stop()
	select {
	case w.stt <- struct{}{}:
		return func() { <-w.stt }, nil
	case <-t.C:
		return nil, errSTTBusy
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// sttFull reports whether every place of sttSlot is taken: the next
// claim then takes images only (on 12-13 Nov, with videos first by
// deadline, the other workers kept claiming videos, waiting for the slot
// and putting them back, and images barely got through).
func (w *Worker) sttFull() bool {
	if !w.Cfg.Video.Enabled || w.Cfg.Video.STTProvider == "" {
		return false
	}
	w.sttInit()
	return len(w.sttVideos) >= cap(w.sttVideos)
}

// policySkip is the reason a job is acknowledged without analysis, or ""
// when it is analysed: fbs's media by kind (analysis.media.kinds), the
// contract's by type and role (analysis.media.contract_kinds).
func (w *Worker) policySkip(j core.MediaJob) string {
	if j.AckFormat == core.AckContract {
		pair := j.Kind + "/" + j.Role
		if !w.analysed("contract:"+pair) && !w.analysed("contract:"+j.Platform+":"+pair) {
			return "policy:" + pair
		}
	} else if !w.analysed(j.Kind) {
		return "policy"
	}
	if j.IsVideo() && !w.Cfg.Video.Enabled {
		return "policy:video_disabled"
	}
	return ""
}

// errCode is a failure's short reason, for the contract's acknowledgement.
func errCode(err error) string {
	switch {
	case errors.Is(err, ErrTooLarge):
		return "too_large"
	case errors.Is(err, ErrUndecodable):
		return "undecodable"
	case errors.Is(err, ErrGone):
		return "gone"
	case errors.Is(err, ErrNoFFmpeg):
		return "no_ffmpeg"
	}
	return "error"
}

// asking is how a file is asked about: the parts of its request, their
// instructions and answer form, and the version of the topic list in them.
type asking struct {
	parts  prompt.MediaParts
	system string
	schema map[string]any
	topics string // "" when it only perceives
}

// asks is how files are asked about now.
func (w *Worker) asks() asking {
	a := asking{parts: w.P.MediaParts()}
	var tax *taxonomy.Taxonomy
	if a.system, a.schema, tax = w.P.MediaPrompt(); !a.parts.Perceive {
		a.topics = tax.Version
	}
	return a
}

// asksAs is asks as it is with media.perceive_only on, or off.
func (w *Worker) asksAs(perceive bool) asking {
	a, tax := asking{parts: w.P.MediaParts()}, w.P.Taxonomy()
	a.parts.Perceive, a.parts.NameMoods = perceive, perceive && w.P.Cfg.Media.NameMoods
	if !perceive {
		a.topics = tax.Version
	}
	a.system, a.schema = prompt.MediaSystem(tax, a.parts), prompt.MediaSchema(tax, a.parts)
	return a
}

func (w *Worker) analysed(kind string) bool {
	w.once.Do(func() {
		w.kinds = map[string]bool{}
		for _, k := range w.Cfg.Kinds {
			w.kinds[k] = true
		}
		for _, k := range w.Cfg.ContractKinds {
			w.kinds["contract:"+k] = true
		}
	})
	return w.kinds[kind]
}

// Run processes jobs with analysis.media.workers goroutines until ctx ends.
func (w *Worker) Run(ctx context.Context) error {
	if n, err := w.P.Store.WakeCommentMedia(ctx); err != nil {
		slog.Warn("analysis: comments' media not woken", "err", err)
	} else if n > 0 {
		slog.Info("analysis: comments' media woken, to look at again", "files", n)
	}
	var wg sync.WaitGroup
	n := FitWorkers(w.Cfg.Workers, ContainerMemoryLimit(cgroupRoot), int64(w.Cfg.WorkerMemoryMiB)<<20)
	if n < w.Cfg.Workers {
		slog.Warn("analysis: fewer media workers than configured, to fit the container's memory limit",
			"configured", w.Cfg.Workers, "running", n, "worker_memory_mib", w.Cfg.WorkerMemoryMiB)
	}
	// While the queue is empty one worker polls, less and less often up to
	// media.idle_poll (run.Idle): the database is shared.
	batches := w.runBatches(ctx)
	idle := &run.Idle{Min: w.Cfg.Poll, Max: w.Cfg.IdlePoll}
	if idle.Min <= 0 {
		idle.Min = time.Second
	}
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				n, err := w.Once(ctx)
				if err != nil && ctx.Err() == nil {
					slog.Warn("analysis: media", "err", err)
				}
				if n > 0 {
					idle.Busy()
					continue
				}
				idle.Wait(ctx)
			}
		}()
	}
	wg.Wait()
	batches()
	w.compares.Wait()
	return nil
}

// Once claims and processes one job; it returns how many it processed.
func (w *Worker) Once(ctx context.Context) (int, error) {
	if w.storagePaused() {
		return 0, nil
	}
	jobs, err := w.claim(ctx)
	if err != nil || len(jobs) == 0 {
		return 0, err
	}
	for _, j := range jobs {
		w.process(ctx, j)
	}
	return len(jobs), nil
}

// postsQuiet is how long the files of posts and comments aren't looked for
// again once none was due, while there are accounts' pictures to take. The
// look reads past every one that waits for the budget.
const postsQuiet = 5 * time.Second

// claim leases the next job: a file of a post or comment, and only when none
// is due an account's own picture (since 1 Jan 2027: 11,599 files of posts and
// comments were deleted unread in a day while commenters' pictures, a hundred
// thousand an hour, had the nearest deadlines). With pages_first a followed
// page's own picture goes before all: a commenter's looks the same until its
// account is looked up.
func (w *Worker) claim(ctx context.Context) ([]core.MediaJob, error) {
	imagesOnly, framesDue := w.sttFull(), w.Cfg.Video.FramesOnlyWithin
	get := func(o store.MediaOrder) ([]core.MediaJob, error) {
		return w.P.Store.ClaimMediaJobs(ctx, 1, w.Cfg.Lease, imagesOnly, framesDue, o)
	}
	if w.Cfg.PagesFirst {
		if jobs, err := get(store.MediaOrder{Pages: true}); err != nil || len(jobs) > 0 {
			ametrics.MediaPagePictures.WithLabelValues("taken").Add(float64(len(jobs)))
			return jobs, err
		}
	}
	first := func(orders []store.MediaOrder) ([]core.MediaJob, error) {
		for _, o := range orders {
			if jobs, err := get(o); err != nil || len(jobs) > 0 {
				return jobs, err
			}
		}
		return nil, nil
	}
	var platforms []string
	if w.Cfg.RecentFirst > 0 {
		var err error
		if platforms, err = w.pendingPlatforms(ctx); err != nil {
			return nil, err
		}
	}
	quiet := time.Now().UnixNano() < w.postsAfter.Load()
	if quiet {
		if jobs, err := first(w.accountOrders(platforms)); err != nil || len(jobs) > 0 {
			return jobs, err
		}
	}
	if jobs, err := first(w.postOrders(platforms)); err != nil || len(jobs) > 0 {
		return jobs, err
	}
	w.postsAfter.Store(time.Now().Add(postsQuiet).UnixNano())
	if quiet {
		return nil, nil
	}
	return first(w.accountOrders(platforms))
}

// postOrders is where a claim looks for a file of a post or comment. Nearest
// deadline first, unless media.recent_first: then the newest of the files
// announced within it, the platforms taking turns (store.MediaTurns), and
// after them the rest by deadline; deadline_share of the claims go first to
// the files due within deadline_within (the owner's D-060 with the master's
// rule, 13 Nov: a file in its last hours isn't starved by new ones while the
// budget has room). Files marked as history (an old post's or comment's) come
// after all of these, nearest deadline first: a new post's file that has
// waited for the budget goes before them. With deadline_old they have a part
// of deadline_share's claims, when no new one is in its last hours.
func (w *Worker) postOrders(platforms []string) []store.MediaOrder {
	var orders []store.MediaOrder
	if w.Cfg.RecentFirst > 0 {
		if w.deadlineTurn() {
			orders = append(orders, store.MediaOrder{DueWithin: w.Cfg.DeadlineWithin, Files: store.NewFiles, Whose: store.PostFiles})
			if w.Cfg.DeadlineOld {
				orders = append(orders, store.MediaOrder{DueWithin: w.Cfg.DeadlineWithin, Files: store.OldFiles, Whose: store.PostFiles})
			}
		}
		if len(platforms) > 0 {
			orders = append(orders, store.MediaOrder{Newest: w.Cfg.RecentFirst, Files: store.NewFiles,
				Turns: store.MediaTurns(platforms, w.turns.Add(1)-1, false)})
		}
	}
	return append(orders, store.MediaOrder{Files: store.NewFiles, Whose: store.PostFiles},
		store.MediaOrder{Files: store.OldFiles, Whose: store.PostFiles})
}

// accountOrders is where a claim looks for an account's own picture: the same
// order, without the deadline's turns and history, which they have none of.
func (w *Worker) accountOrders(platforms []string) []store.MediaOrder {
	var orders []store.MediaOrder
	if len(platforms) > 0 {
		orders = append(orders, store.MediaOrder{Newest: w.Cfg.RecentFirst, Files: store.NewFiles,
			Turns: store.MediaTurns(platforms, w.accountTurns.Add(1)-1, true)})
	}
	return append(orders, store.MediaOrder{Whose: store.AccountPictures})
}

// pendingPlatforms are the platforms with pending files, as of the last
// minute.
func (w *Worker) pendingPlatforms(ctx context.Context) ([]string, error) {
	w.platformsMu.Lock()
	defer w.platformsMu.Unlock()
	if len(w.platforms) > 0 && time.Since(w.platformsAt) < time.Minute {
		return w.platforms, nil
	}
	p, err := w.P.Store.MediaPlatforms(ctx)
	if err != nil {
		return nil, fmt.Errorf("platforms with files waiting: %w", err)
	}
	w.platforms, w.platformsAt = p, time.Now()
	return p, nil
}

// deadlineTurn reports whether this claim is one of deadline_share's, as
// close to that share of the claims as whole claims allow (a quarter: the
// 1st, 5th, 9th...).
func (w *Worker) deadlineTurn() bool {
	share := w.Cfg.DeadlineShare
	if share <= 0 || w.Cfg.DeadlineWithin <= 0 {
		return false
	}
	n := float64(w.claims.Add(1) - 1)
	return math.Ceil((n+1)*share) > math.Ceil(n*share)
}

func (w *Worker) process(ctx context.Context, j core.MediaJob) {
	consumer := w.Cfg.Consumer
	if skip := w.policySkip(j); skip != "" {
		w.finish(ctx, store.MediaResult{Job: j, Consumer: consumer, SkipReason: skip}, "skipped")
		return
	}
	// A profile picture or banner only of a monitored account (D-061).
	if w.monitoredOnly(j) {
		ok, err := w.P.Store.IsSource(ctx, j.SourceID)
		if err != nil {
			slog.Warn("analysis: media account not looked up; trying again later", "media", j.MediaID, "err", err)
			if rerr := w.P.Store.ReleaseMedia(context.WithoutCancel(ctx), j.MediaID, time.Minute); rerr != nil {
				slog.Error("analysis: media job not released", "media", j.MediaID, "err", rerr)
			}
			return
		}
		if wait := w.accountWait(j); !ok && wait > 0 {
			ametrics.Media.WithLabelValues(j.Kind, "waiting_for_account").Inc()
			if rerr := w.P.Store.HoldMediaForAccount(context.WithoutCancel(ctx), j.MediaID, j.SourceID, wait); rerr != nil {
				slog.Error("analysis: media job not released", "media", j.MediaID, "err", rerr)
			}
			return
		}
		if !ok {
			// A commenter's profile picture (the owner's D-097): its faces
			// are looked for, but it gets no vision description (D-061
			// stands for that), and it is acknowledged as before.
			if j.Role == "profile_picture" && w.facesMissing(j) && w.facesCanWait(j) {
				ametrics.FaceAvatars.WithLabelValues("held").Inc()
				if rerr := w.P.Store.ReleaseMedia(context.WithoutCancel(ctx), j.MediaID, facesMissingRetry); rerr != nil {
					slog.Error("analysis: media job not released", "media", j.MediaID, "err", rerr)
				}
				return
			}
			if j.Role == "profile_picture" && w.facesOn(j) {
				var wait *avatarWait
				switch err := w.avatarFaces(ctx, j); {
				case errors.As(err, &wait):
					if rerr := w.P.Store.HoldMediaForAccount(context.WithoutCancel(ctx), j.MediaID, j.SourceID, wait.For); rerr != nil {
						slog.Error("analysis: media job not released", "media", j.MediaID, "err", rerr)
					}
					return
				case err != nil:
					w.releaseForFaces(ctx, j, err)
					return
				}
			}
			w.finish(ctx, store.MediaResult{Job: j, Consumer: consumer, SkipReason: "policy:not_monitored"}, "skipped")
			return
		}
	}
	// The same file (SHA-256) analysed before, under another media ID: its
	// result is reused, without calling a provider (nor fetching the file,
	// unless its faces are still to be looked for).
	var asked provider.Request
	var sound heard
	same, err := w.samePicture(ctx, j)
	if err != nil {
		slog.Warn("analysis: a post's other picture not looked up; it is read on its own", "media", j.MediaID, "err", err)
	}
	res, reused, err := w.reuse(ctx, j, same)
	if err == nil && !reused {
		free, mine := w.take(j, same)
		defer free()
		if !mine {
			// A carousel's own picture and the first one in it are one file,
			// and come together: the second takes over the first's result.
			err = &batchWait{For: twinSoon, Outcome: "waiting_for_twin"}
		} else {
			// The other may have been stored since it was looked for.
			res, reused, err = w.reuse(ctx, j, same)
		}
	}
	if err == nil && reused {
		if err = w.facesOnly(ctx, j); err == nil {
			outcome := "reused"
			if res.ReusedFrom == same {
				outcome = "reused_list"
			}
			w.finish(ctx, *res, outcome)
			return
		}
	} else if err == nil {
		res, asked, err = w.analyse(ctx, j, &sound)
	}
	if err != nil {
		if errors.Is(err, errBatched) || errors.Is(err, errNotBatched) {
			// In a batch, its job stays leased until the answer is stored.
			return
		}
		if ctx.Err() != nil {
			// Shutting down: the job was cut, not failed. It comes back
			// without losing a try (the TTL still applies).
			if rerr := w.P.Store.ReleaseMedia(context.WithoutCancel(ctx), j.MediaID, 0); rerr != nil {
				slog.Error("analysis: media job not released", "media", j.MediaID, "err", rerr)
			}
			return
		}
		if wait := (*ownerWait)(nil); errors.As(err, &wait) {
			// Not a failure: its post isn't stored yet (ingest paused, or
			// the post comes later). Storing the post wakes it.
			outcome := "waiting_for_post"
			if wait.Choice {
				outcome = "waiting_for_choice"
			}
			ametrics.Media.WithLabelValues(j.Kind, outcome).Inc()
			until := wait.Until
			if r := time.Now().Add(ownerRecheck); r.Before(until) {
				until = r
			}
			if rerr := w.P.Store.HoldMediaForOwner(context.WithoutCancel(ctx), j.MediaID, j.OwnerContentID, until); rerr != nil {
				slog.Error("analysis: media job not released", "media", j.MediaID, "err", rerr)
			}
			return
		}
		if errors.Is(err, errFacesUnavailable) {
			w.releaseForFaces(ctx, j, err)
			return
		}
		if errors.Is(err, errStorageDown) {
			// The storage's trouble, not this file's.
			ametrics.Media.WithLabelValues(j.Kind, "storage_unavailable").Inc()
			if rerr := w.P.Store.ReleaseMedia(context.WithoutCancel(ctx), j.MediaID, storageRetry); rerr != nil {
				slog.Error("analysis: media job not released", "media", j.MediaID, "err", rerr)
			}
			return
		}
		if errors.Is(err, errBudget) {
			// Not a failure: wait for budget (the TTL still applies).
			if rerr := w.P.Store.ReleaseMedia(context.WithoutCancel(ctx), j.MediaID, w.budgetHold(j)); rerr != nil {
				slog.Error("analysis: media job not released", "media", j.MediaID, "err", rerr)
			}
			return
		}
		if errors.Is(err, errOld) {
			ametrics.Media.WithLabelValues(j.Kind, "history_marked").Inc()
			if rerr := w.P.Store.MarkMediaHistory(context.WithoutCancel(ctx), j.MediaID); rerr != nil {
				slog.Error("analysis: media job not marked as history", "media", j.MediaID, "err", rerr)
			}
			return
		}
		if errors.Is(err, errHistory) {
			// Not a failure either: live files keep the rest of the cap.
			ametrics.Media.WithLabelValues(j.Kind, "history_waits").Inc()
			if rerr := w.P.Store.ReleaseMedia(context.WithoutCancel(ctx), j.MediaID, historyRetryAfter); rerr != nil {
				slog.Error("analysis: media job not released", "media", j.MediaID, "err", rerr)
			}
			return
		}
		if wait := (*batchWait)(nil); errors.As(err, &wait) {
			ametrics.Media.WithLabelValues(j.Kind, wait.Outcome).Inc()
			if rerr := w.P.Store.ReleaseMedia(context.WithoutCancel(ctx), j.MediaID, wait.For); rerr != nil {
				slog.Error("analysis: media job not released", "media", j.MediaID, "err", rerr)
			}
			return
		}
		if errors.Is(err, provider.ErrNoCredit) {
			// The account's money is used up: no file loses a try for it.
			ametrics.Media.WithLabelValues(j.Kind, "no_credit").Inc()
			if rerr := w.P.Store.ReleaseMedia(context.WithoutCancel(ctx), j.MediaID, creditHold); rerr != nil {
				slog.Error("analysis: media job not released", "media", j.MediaID, "err", rerr)
			}
			return
		}
		if errors.Is(err, registry.ErrUnavailable) {
			// The provider's circuit is open (its calls have been failing):
			// not this file's fault. It comes back after the circuit's
			// cooldown without losing a try; before 13 Nov it counted one,
			// and an outage longer than a few cooldowns would have failed
			// files for good (the TTL still applies).
			ametrics.Media.WithLabelValues(j.Kind, "provider_unavailable").Inc()
			if rerr := w.P.Store.ReleaseMedia(context.WithoutCancel(ctx), j.MediaID, providerRetryAfter); rerr != nil {
				slog.Error("analysis: media job not released", "media", j.MediaID, "err", rerr)
			}
			return
		}
		if errors.Is(err, errSTTBusy) || errors.Is(err, provider.ErrUnavailable) {
			// Not a failure either: speech-to-text is busy with another
			// video, or no server can be reached (down, or not ready yet);
			// this one comes back later (the TTL still applies).
			ametrics.STTDeferred.WithLabelValues().Inc()
			if rerr := w.P.Store.ReleaseMedia(context.WithoutCancel(ctx), j.MediaID, w.Cfg.Video.STTRetryAfter); rerr != nil {
				slog.Error("analysis: media job not released", "media", j.MediaID, "err", rerr)
			}
			return
		}
		if errors.Is(err, ErrNotReadYet) && canWait(j) {
			ametrics.Media.WithLabelValues(j.Kind, "unknown_format").Inc()
			slog.Warn("analysis: media in a format not read yet; kept for later", "media", j.MediaID, "platform", j.Platform,
				"kind", j.Kind, "err", err)
			if rerr := w.P.Store.ReleaseMedia(context.WithoutCancel(ctx), j.MediaID, notReadYetRetry); rerr != nil {
				slog.Error("analysis: media job not released", "media", j.MediaID, "err", rerr)
			}
			return
		}
		if errors.Is(err, ErrGone) && j.NotChosen {
			// Its comment was chosen after it had been acknowledged, and its
			// collector has deleted it: the comment is read by its text alone.
			w.finish(ctx, store.MediaResult{Job: j, Consumer: consumer, SkipReason: store.CommentNotChosen}, "comment_chosen_late")
			return
		}
		permanent := errors.Is(err, ErrUndecodable) || errors.Is(err, ErrGone) || errors.Is(err, ErrTooLarge) ||
			errors.Is(err, ErrNoFFmpeg)
		outcome := "failed_retry"
		if permanent {
			outcome = "failed_permanent"
		}
		ametrics.Media.WithLabelValues(j.Kind, outcome).Inc()
		slog.Warn("analysis: media job failed", "media", j.MediaID, "platform", j.Platform, "kind", j.Kind, "permanent", permanent, "err", err)
		if ferr := w.P.Store.FailMedia(context.WithoutCancel(ctx), j, consumer, errCode(err), err.Error(), permanent, w.Cfg.MaxTries); ferr != nil {
			slog.Error("analysis: media failure not recorded", "media", j.MediaID, "err", ferr)
		}
		return
	}
	outcome := "analyzed"
	if res.SkipReason == store.CommentNotChosen {
		outcome = "comment_not_chosen"
	}
	if w.finish(ctx, *res, outcome) && res.SkipReason == "" {
		w.compare(ctx, j, res, asked)
		w.compareSpeech(ctx, j, sound)
	}
}

// reuse returns the stored analysis of an identical file, or of same, the same
// picture in another size (samePicture), for this job; an ownerWait error while
// its post isn't stored, so the reused result is dated by its own post.
func (w *Worker) reuse(ctx context.Context, j core.MediaJob, same string) (*store.MediaResult, bool, error) {
	from, res, prov, ok, err := w.P.Store.MediaBySHA(ctx, j.Sha256, j.MediaID)
	if err == nil && !ok && same != "" {
		from, res, prov, ok, err = w.P.Store.MediaByID(ctx, same)
	}
	if err != nil {
		slog.Warn("analysis: identical media not looked up; analysing", "media", j.MediaID, "err", err)
		return nil, false, nil
	}
	if !ok {
		return nil, false, nil
	}
	owner, err := w.P.Store.OwnerContext(ctx, j.OwnerContentID)
	if err == nil {
		if werr := w.waitForOwner(j, owner); werr != nil {
			return nil, false, werr
		}
	}
	ownerAt := owner.CreatedAt
	if err != nil || ownerAt.IsZero() {
		ownerAt = time.Now().UTC()
	}
	prov.Route, prov.Lane = core.RouteImage, core.LaneRealtime
	if j.IsVideo() {
		prov.Route = core.RouteVideo
	}
	prov.SchemaVersion = prompt.SchemaOf(prov.PromptVersion)
	return &store.MediaResult{Job: j, Result: res, Prov: prov, OwnerTime: ownerAt, Consumer: w.Cfg.Consumer, ReusedFrom: from}, true, nil
}

// storeWithin is how long storing an answer may still take once the pod is
// told to stop (its grace period is 60 seconds).
const storeWithin = 20 * time.Second

// keep is a context for storing an answer that is already paid for: it
// outlives ctx, the pod's, by storeWithin. Lost, the file would wait for
// its lease to end and be paid for again.
func keep(ctx context.Context) (context.Context, context.CancelFunc) {
	kept, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(storeWithin, cancel) })
	return kept, func() { stop(); cancel() }
}

// finish stores a result and acknowledges the file; it reports whether it
// was stored.
func (w *Worker) finish(ctx context.Context, r store.MediaResult, outcome string) bool {
	ctx, cancel := keep(ctx)
	defer cancel()
	if err := w.P.Store.FinishMedia(ctx, r); err != nil {
		slog.Error("analysis: media result not stored", "media", r.Job.MediaID, "err", err)
		return false
	}
	ametrics.Media.WithLabelValues(r.Job.Kind, outcome).Inc()
	countCover(r.Cover)
	return true
}

// facesMeanwhile looks for the faces of a file that waits for the budget:
// they cost nothing, and the file may be deleted before its turn. It returns
// waits, why the file waits; or errFacesUnavailable, so that the file comes
// back for its faces after analysis.faces.retry_after rather than after the
// budget's much longer wait.
func (w *Worker) facesMeanwhile(ctx context.Context, j core.MediaJob, waits error) error {
	if !w.facesOn(j) {
		return waits
	}
	if err := w.facesAlone(ctx, j); err != nil {
		return err
	}
	return waits
}

// analyse fetches the file and runs the vision model (with frames and a
// transcript for videos). It also returns the request answered, and fills
// sound with a video's, for the comparison of two speech models.
func (w *Worker) analyse(ctx context.Context, j core.MediaJob, sound *heard) (*store.MediaResult, provider.Request, error) {
	route := core.RouteImage
	if j.IsVideo() {
		route = core.RouteVideo
	}
	rc, ok := w.P.Cfg.Routes[route]
	if !ok || !rc.On() {
		return &store.MediaResult{Job: j, Consumer: w.Cfg.Consumer, SkipReason: "route_disabled:" + route}, provider.Request{}, nil
	}
	if w.deleted(ctx, j) {
		return nil, provider.Request{}, ErrGone
	}
	owner, err := w.P.Store.OwnerContext(ctx, j.OwnerContentID)
	if err != nil {
		return nil, provider.Request{}, err
	}
	if err := w.ownPage(ctx, j, &owner); err != nil {
		return nil, provider.Request{}, err
	}
	// A picture on a comment that isn't chosen for reading isn't paid for.
	// Its faces are looked for, as a commenter's profile picture's are: that
	// costs nothing.
	if w.onlyIfChosen(j) && !owner.Stored {
		if err := w.waitForChoice(j); err != nil {
			return nil, provider.Request{}, err
		}
		if err := w.facesOnly(ctx, j); err != nil {
			return nil, provider.Request{}, err
		}
		return &store.MediaResult{Job: j, Consumer: w.Cfg.Consumer, SkipReason: store.CommentNotChosen}, provider.Request{}, nil
	}
	// A cover whose video is still to be read goes with it.
	if wait, err := w.coverWaits(ctx, j); err != nil {
		return nil, provider.Request{}, err
	} else if wait > 0 {
		return nil, provider.Request{}, w.facesMeanwhile(ctx, j, &batchWait{For: wait, Outcome: "waiting_for_video"})
	}
	// The first look at an old post's file: marked, it goes after those of
	// new posts, with or without money.
	if w.Cfg.RecentFirst > 0 && !j.History && w.isHistory(j, owner) {
		return nil, provider.Request{}, w.facesMeanwhile(ctx, j, errOld)
	}
	// The day's (or the route's) budget already spent: back to the queue
	// before the file is fetched or decoded, so a paused budget costs no
	// download and no CPU. The exact check, with the request's estimate,
	// still comes before the paid call. Faces cost nothing: with faces on,
	// the file is fetched for them alone first (once: a file whose faces
	// are known is only linked).
	if spent, err := w.P.Budget.Exhausted(ctx, route); err != nil {
		return nil, provider.Request{}, err
	} else if spent {
		return nil, provider.Request{}, w.facesMeanwhile(ctx, j, errBudget)
	}
	// The same when the provider's account has no credit left.
	if w.P.Providers.NoCredit(rc.Provider) {
		return nil, provider.Request{}, w.facesMeanwhile(ctx, j, provider.ErrNoCredit)
	}
	// Its post isn't stored yet: the file waits for it, so the post's text
	// and captions go with it, before anything is fetched.
	if err := w.waitForOwner(j, owner); err != nil {
		return nil, provider.Request{}, err
	}
	// An old post's file, once history has used its share of the cap: as
	// with the budget spent, before anything is fetched.
	if waits, err := w.historyWaits(ctx, route, j, owner); err != nil {
		return nil, provider.Request{}, err
	} else if waits {
		return nil, provider.Request{}, w.facesMeanwhile(ctx, j, errHistory)
	}
	// An old post's file goes into a batch, at half the price.
	batch := w.inBatch(route, rc, j, owner)
	if batch {
		if wait, err := w.batchWaits(ctx, j); err != nil {
			return nil, provider.Request{}, err
		} else if wait != nil {
			return nil, provider.Request{}, w.facesMeanwhile(ctx, j, wait)
		}
	}
	// A video without the platform's captions needs speech-to-text: it
	// takes a slot before the file is fetched, so a busy server sends it
	// back to the queue before any work is done. It gives it back once its
	// sound is heard, or turns out to have none.
	heardAll := func() {}
	// Near its deadline with no slot, it goes ahead from its frames alone.
	framesOnly, kurdish := false, ""
	if j.IsVideo() && owner.Captions == "" && w.Cfg.Video.STTProvider != "" {
		kurdish = w.kurdish(ctx, j, owner)
	}
	skipSpeech := kurdish != "" && w.Cfg.Video.SkipKurdish
	if j.IsVideo() && owner.Captions == "" && w.Cfg.Video.STTProvider != "" && !skipSpeech {
		release, err := w.sttSlot(ctx)
		switch {
		case err == nil:
			heardAll = release
			defer heardAll()
		case errors.Is(err, errSTTBusy) && w.nearDeadline(j):
			framesOnly = true
		default:
			return nil, provider.Request{}, err
		}
	}
	// The file: a video streams to a temporary file for ffmpeg, an image
	// to a buffer bounded by image_max_bytes.
	var videoPath string
	var imageData []byte
	if j.IsVideo() {
		path, err := w.fetchVideo(ctx, j)
		if err != nil {
			return nil, provider.Request{}, err
		}
		defer func() { _ = os.Remove(path) }()
		videoPath = path
	} else {
		var buf bytes.Buffer
		if err := w.fetch(ctx, j, w.Cfg.ImageMaxBytes, &buf); err != nil {
			return nil, provider.Request{}, err
		}
		imageData = buf.Bytes()
	}
	ownerAt := owner.CreatedAt
	if ownerAt.IsZero() {
		ownerAt = time.Now().UTC()
	}
	var images []provider.Image
	var audio []byte
	var codes []core.QRCode
	var with *cover // the post's cover, in the same request; nil: none, or given on
	defer func() {
		if with != nil {
			w.leaveCover(ctx, with)
		}
	}()
	if j.IsVideo() {
		f, err := w.video(ctx, j, videoPath, w.qrFrameSide(j), true)
		if err != nil {
			return nil, provider.Request{}, err
		}
		defer func() { _ = f.Close() }()
		if w.qrOn(j) {
			codes = readVideoQR(j, f)
		}
		// Its faces, from the frames as taken (larger with faces on),
		// before the paid call; as for an image.
		if w.facesOn(j) {
			if err := w.videoFaces(ctx, j, videoPath, f); err != nil {
				if w.facesCanWait(j) {
					return nil, provider.Request{}, err
				}
				ametrics.FaceFiles.WithLabelValues("missed").Inc()
				slog.Warn("analysis: faces not looked for, near the file's deadline; analysed without them", "media", j.MediaID, "err", err)
			}
		}
		if images, err = w.frames(j, f); err != nil {
			return nil, provider.Request{}, err
		}
		audio = f.Audio
		if with = w.takeCover(ctx, j); with != nil {
			images = append(images, provider.Image{MediaType: "image/jpeg", Data: with.image})
			codes = qr.Add(codes, with.codes...)
		}
	} else {
		img, faceImg, full, err := w.readImage(ctx, j, imageData)
		if err != nil {
			return nil, provider.Request{}, err
		}
		if w.qrOn(j) {
			codes = readImageQR(j, full)
		}
		// Its faces, before the paid call: the server unreachable sends
		// the file back to the queue (errFacesUnavailable), unless its
		// deadline is near.
		if w.facesOn(j) {
			if err := w.findFaces(ctx, j, faceImg); err != nil {
				if w.facesCanWait(j) {
					return nil, provider.Request{}, err
				}
				ametrics.FaceFiles.WithLabelValues("missed").Inc()
				slog.Warn("analysis: faces not looked for, near the file's deadline; analysed without them", "media", j.MediaID, "err", err)
			}
		}
		images = append(images, provider.Image{MediaType: "image/jpeg", Data: img})
	}
	// The video's transcript: the post's caption track when the platform
	// gave one (free), else speech-to-text, which is paid per minute and
	// counts toward the budget, so the check comes before transcribing.
	var transcript, transcriptLang, transcriptSource string
	var transcriptCut int
	var pieces *core.TranscriptPieces
	var stt provider.Transcriber
	var sttModel string
	minutes := AudioMinutes(audio)
	if j.IsVideo() && owner.Captions != "" {
		transcript, transcriptLang, transcriptSource = textnorm.Truncate(owner.Captions, 20000), owner.CaptionsLang, "platform_captions"
	} else if !framesOnly && !skipSpeech {
		stt, sttModel = w.transcriber(audio)
	}
	noSpeech := skipSpeech
	if framesOnly {
		ametrics.Transcribed.WithLabelValues(w.Cfg.Video.STTProvider, "frames_only").Inc()
		slog.Info("analysis: video near its deadline without a speech-to-text slot; analysing its frames only",
			"media", j.MediaID, "deadline_in", time.Until(j.DeleteAfter).Round(time.Minute))
		noSpeech = true
	}
	speechCost := 0.0
	turnOver := func() {}
	if stt != nil {
		speechCost = minutes * w.P.Pricing.Price(sttModel).PerMinute
		// Its turn at a server, before the budget is asked: that may have
		// been spent while it waited.
		done, err := w.sttTurn(ctx)
		if err != nil {
			return nil, provider.Request{}, err
		}
		turnOver = sync.OnceFunc(done)
		defer turnOver()
	} else {
		heardAll()
	}
	ask := w.asks()
	spoken := int(minutes * 900) // characters a transcript of this audio will add
	if transcript != "" {
		spoken = len(transcript)
	}
	price := w.P.Pricing.Estimate(rc.Model, len(ask.system), len(owner.Text)+spoken, len(images), 250, batch)
	if batch {
		price = w.batchPrice(ctx, route, price)
	}
	est := price.HitUSD + speechCost
	if ok, err := w.P.Budget.Allow(ctx, route, est, false); err != nil || !ok {
		if err == nil {
			err = errBudget
		}
		return nil, provider.Request{}, err
	}
	if stt != nil {
		start := time.Now()
		var text string
		var err error
		if most := w.Cfg.Video.STTSplitSeconds; most > 0 {
			var n core.TranscriptPieces
			text, n, err = speech.Transcribe(ctx, stt, w.Cfg.Video.FFmpeg, audio, w.Cfg.Video.STTLanguage, most)
			pieces = &n
		} else {
			text, err = stt.Transcribe(ctx, audio, "audio.mp3", w.Cfg.Video.STTLanguage)
		}
		turnOver()
		heardAll()
		if err != nil {
			pieces = nil // no transcript, or none yet
		}
		switch {
		case err == nil:
			ametrics.Transcribed.WithLabelValues(w.Cfg.Video.STTProvider, "ok").Inc()
			text, transcriptCut = textnorm.CutLoops(text, w.Cfg.Video.STTMaxRepeats)
			if transcriptCut > 0 {
				ametrics.TranscriptsCut.WithLabelValues(sttModel).Inc()
			}
			if pieces != nil {
				ametrics.SpeechPieces.WithLabelValues(sttModel, "sent").Add(float64(pieces.Sent))
				ametrics.SpeechPieces.WithLabelValues(sttModel, "skipped").Add(float64(pieces.Skipped))
				ametrics.SpeechPieces.WithLabelValues(sttModel, "at_limit").Add(float64(pieces.AtLimit))
			}
			transcript = textnorm.Truncate(text, 20000)
			transcriptLang, transcriptSource = w.Cfg.Video.STTLanguage, sttModel
			if w.Cfg.Video.Compare.Enabled && kurdish == "" {
				// No speech model here knows Kurdish: nothing to compare.
				*sound = heard{sound: audio, text: transcript, model: sttModel, took: time.Since(start)}
			}
			// Logged as a request of its own, so the day's spend (read back
			// from the request log) includes it.
			w.P.Budget.Add(route, speechCost)
			w.record(ctx, uuid.NewString(), route, w.Cfg.Video.STTProvider, sttModel, false, j.MediaID,
				&provider.Response{Latency: time.Since(start)}, speechCost)
		case errors.Is(err, provider.ErrUnavailable) && w.nearDeadline(j):
			// No server reachable, and the deadline near: its frames alone.
			ametrics.Transcribed.WithLabelValues(w.Cfg.Video.STTProvider, "frames_only").Inc()
			slog.Warn("analysis: no speech-to-text server reachable near the video's deadline; analysing its frames only",
				"media", j.MediaID, "err", err)
			noSpeech, speechCost = true, 0
		case errors.Is(err, provider.ErrUnavailable):
			ametrics.Transcribed.WithLabelValues(w.Cfg.Video.STTProvider, "unavailable").Inc()
			return nil, provider.Request{}, fmt.Errorf("transcribe: %w", err)
		case serverError(err) && j.Tries >= w.Cfg.MaxTries:
			// The video's last try, and the speech-to-text server still
			// answers with an error: its frames are analysed without a
			// transcript rather than the whole video failing (the master,
			// 11 Nov). Its transcript_source reads "none".
			ametrics.Transcribed.WithLabelValues(w.Cfg.Video.STTProvider, "error").Inc()
			slog.Warn("analysis: speech-to-text failed on the video's last try; analysing its frames without a transcript",
				"media", j.MediaID, "err", err)
			noSpeech, speechCost = true, 0
		default:
			ametrics.Transcribed.WithLabelValues(w.Cfg.Video.STTProvider, "error").Inc()
			return nil, provider.Request{}, fmt.Errorf("transcribe: %w", err)
		}
	}
	about, version := prompt.MediaAbout(j.Role), ask.parts.PromptVersion()
	if with != nil {
		about, version = ask.parts.Cover(), version+prompt.WithCover
	}
	req := w.request(rc, j, owner, ask, about, transcript, images)
	var said *store.MediaSpeech
	if j.IsVideo() {
		said = &store.MediaSpeech{Transcript: transcript, Cut: transcriptCut, Pieces: pieces, USD: speechCost}
		if transcript != "" {
			// The contract wants both with every transcript: "und"
			// (undetermined) when the language isn't known.
			said.Lang, said.Source = orDefault(transcriptLang, "und"), orDefault(transcriptSource, w.Cfg.Video.STTProvider)
		} else if noSpeech {
			said.Source = "none"
		}
	}
	countKurdish := func() {
		if kurdish == "" {
			return
		}
		outcome := "transcribed"
		if transcript == "" {
			outcome = "no_transcript"
		}
		ametrics.KurdishVideos.WithLabelValues(kurdish, outcome).Inc()
	}
	if batch {
		kept := store.MediaBatchContext{PromptVersion: version, SchemaVersion: ask.parts.SchemaVersion(),
			TaxonomyVersion: ask.topics, Codes: codes, Speech: said}
		if with != nil {
			kept.Cover = with.job.MediaID
		}
		err := w.addToBatch(ctx, j, route, rc, req, price, kept)
		if errors.Is(err, errBatched) {
			countKurdish()
			with = nil // leased with the video's answer
		}
		return nil, provider.Request{}, err
	}
	resp, prov, model, fallback, err := w.call(ctx, route, rc, req)
	if err != nil {
		return nil, provider.Request{}, err
	}
	cost := w.P.Pricing.Cost(model, resp.Usage, false)
	w.P.Budget.Add(route, cost)
	w.record(ctx, req.ID, route, prov, model, fallback, j.MediaID, resp, cost)
	if resp.Refused {
		return &store.MediaResult{Job: j, Consumer: w.Cfg.Consumer, SkipReason: "refused:" + model}, req, nil
	}
	mr, err := w.described(j, route, version, resp.Text, codes)
	if err != nil {
		return nil, provider.Request{}, err
	}
	said.Into(&mr)
	countKurdish()
	var read *core.MediaJob
	if with != nil {
		read, with = &with.job, nil // acknowledged with the video's result
	}
	return &store.MediaResult{Job: j, Result: mr, OwnerTime: ownerAt, Consumer: w.Cfg.Consumer, CostUSD: cost + speechCost, Cover: read,
		Prov: core.Provenance{Provider: prov, Model: model, PromptVersion: version, TaxonomyVersion: ask.topics,
			SchemaVersion: ask.parts.SchemaVersion(), Route: route, Lane: core.LaneRealtime, Fallback: fallback, AnalyzedAt: time.Now().UTC(),
			RequestID: req.ID}}, req, nil
}

// request asks a route's model about a file: its images, what they are, its
// post's text and, for a video, what is said in it. One that only perceives is
// also told whose page it is from and how the platform itself describes it.
func (w *Worker) request(rc config.Route, j core.MediaJob, owner store.Owner, ask asking, about, transcript string, images []provider.Image) provider.Request {
	if w.P.Cfg.Privacy.MaskPII {
		transcript = textnorm.MaskPII(transcript)
	}
	// The owner's text leaves as the text analysis sends it: tagged people
	// hidden, then cut, then contact details masked.
	ownerText := w.P.Outbound(owner.Text, owner.Tags, 1000)
	var hints []prompt.Hint
	for _, m := range w.P.Entities().Find(owner.Text + " " + j.AltText) {
		hints = append(hints, prompt.Hint{ID: m.EntityID, Name: m.Name, Ambiguous: m.Ambiguous})
	}
	if ask.parts.Perceive {
		about = prompt.MediaFrom(about, owner.Page, isComment(j.OwnerContentID), w.P.Outbound(prompt.AltText(j.AltText), nil, 0))
		rc.MaxTokens = max(rc.MaxTokens, prompt.PerceiveTokens)
	}
	return provider.Request{
		ID:         uuid.NewString(),
		Model:      rc.Model,
		System:     ask.system,
		User:       prompt.MediaUser(about, ownerText, hints, transcript, len(images)),
		Images:     images,
		Schema:     ask.schema,
		SchemaName: "media",
		MaxTokens:  rc.MaxTokens,
		Effort:     rc.Effort,
		Thinking:   rc.Thinking,
	}
}

// described reads the model's answer about a file, asked with this prompt
// version, with the QR codes found in it here.
func (w *Worker) described(j core.MediaJob, route, version, answer string, codes []core.QRCode) (core.MediaResult, error) {
	mr, problems, err := w.reading(j, version, answer)
	if err != nil {
		return mr, err
	}
	countCards(route, &mr, problems.Dropped)
	mr.QRCodes = codes
	return mr, nil
}

// ownPage names the page whose profile picture or banner a file is: no post
// that it is on does.
func (w *Worker) ownPage(ctx context.Context, j core.MediaJob, owner *store.Owner) (err error) {
	if owner.Page == "" && accountPicture(j) && j.OwnerContentID != "" && !storedKind(j.OwnerContentID) {
		owner.Page, err = w.P.Store.PageName(ctx, j.OwnerContentID)
	}
	return err
}

// reading checks a model's answer about a file, asked with this prompt version.
func (w *Worker) reading(j core.MediaJob, version, answer string) (core.MediaResult, prompt.Problems, error) {
	if prompt.Perceived(version) {
		mr, problems, err := prompt.ParsePerceived(answer, version, w.P.Entities())
		if err == nil {
			ownCards(j, &mr)
		}
		return mr, problems, err
	}
	mr, problems, err := prompt.ParseMedia(answer, w.P.Taxonomy(), w.P.Entities())
	if err != nil {
		return mr, problems, err
	}
	ownCards(j, &mr)
	mr.Topics = pipelineTopics(mr.Topics, mr.Entities)
	return mr, problems, nil
}

var errBudget = errors.New("media: daily budget reached")

// readImage reads an image as the vision call wants it (a JPEG, its longer
// side at most media.image_max_side, a thumbnail's thumbnail_max_side) and
// as the face server wants it (the file's own bytes at full size, or its
// JPEG conversion: OpenCV doesn't read HEIC or AVIF). full is the image
// itself, at its own size, for the QR reader.
func (w *Worker) readImage(ctx context.Context, j core.MediaJob, data []byte) (vision, face []byte, full image.Image, err error) {
	side := w.Cfg.ImageMaxSide
	if j.Role == "thumbnail" && w.Cfg.ThumbnailMaxSide > 0 && (side <= 0 || w.Cfg.ThumbnailMaxSide < side) {
		side = w.Cfg.ThumbnailMaxSide
	}
	face = data
	full, err = decode(data, w.Cfg.ImageMaxPixels)
	if errors.Is(err, ErrNotReadYet) && w.Cfg.HEIFConvert != "" {
		// HEIC or AVIF (TikTok's photos): converted to JPEG first. If that
		// fails the image waits as before (ErrNotReadYet).
		if name, _ := Sniff(data); Convertible(name) {
			jpg, cerr := ConvertHEIF(ctx, w.Cfg.HEIFConvert, data, w.Cfg.Video.TempDir)
			if cerr == nil {
				slog.Info("analysis: image converted to JPEG", "platform", j.Platform, "format", name)
				face = jpg
				full, err = decode(jpg, w.Cfg.ImageMaxPixels)
			} else if !errors.Is(cerr, ErrNoConverter) {
				slog.Warn("analysis: image not converted", "media", j.MediaID, "platform", j.Platform, "format", name, "err", cerr)
			}
		}
	}
	if err == nil {
		vision, err = shrink(full, side)
	}
	if err != nil {
		return nil, nil, nil, err
	}
	return vision, face, full, nil
}

// facesOnly looks for the faces of a file that gets no vision call now:
// its vision result is reused, or it is a commenter's profile picture.
// errFacesUnavailable sends it back to the queue, unless its deadline is
// near: then it goes on without its faces.
func (w *Worker) facesOnly(ctx context.Context, j core.MediaJob) error {
	if !w.facesOn(j) {
		return nil
	}
	err := w.facesAlone(ctx, j)
	if err == nil || w.facesCanWait(j) {
		return err
	}
	ametrics.FaceFiles.WithLabelValues("missed").Inc()
	slog.Warn("analysis: faces not looked for, near the file's deadline; it goes on without them", "media", j.MediaID, "err", err)
	return nil
}

// releaseForFaces sends a file whose faces couldn't be looked for back to
// the queue: not its fault (the face server or the crops' bucket failed),
// so without losing a try, for analysis.faces.retry_after (the TTL still
// applies; near the deadline it goes on without its faces).
func (w *Worker) releaseForFaces(ctx context.Context, j core.MediaJob, err error) {
	ametrics.FaceFiles.WithLabelValues("unavailable").Inc()
	slog.Warn("analysis: faces not looked for; the file comes back later", "media", j.MediaID, "err", err)
	if rerr := w.P.Store.ReleaseMedia(context.WithoutCancel(ctx), j.MediaID, w.P.Cfg.Faces.RetryAfter); rerr != nil {
		slog.Error("analysis: media job not released", "media", j.MediaID, "err", rerr)
	}
}

// pipelineTopics adds the "@<entity>" topics of the media's linked
// entities, as for text.
func pipelineTopics(topics []string, ents []core.Entity) []string {
	for _, t := range pipeline.EntityTopics(ents) {
		dup := false
		for _, x := range topics {
			dup = dup || x == t
		}
		if !dup {
			topics = append(topics, t)
		}
	}
	return topics
}

// transcriber returns the configured speech-to-text and its model, or nil
// when there is no audio or none is configured.
func (w *Worker) transcriber(audio []byte) (provider.Transcriber, string) {
	name := w.Cfg.Video.STTProvider
	if len(audio) == 0 || name == "" {
		return nil, ""
	}
	t, ok := w.P.Providers.Transcriber(name)
	if !ok {
		return nil, ""
	}
	return t, w.P.Cfg.Providers[name].TranscribeModel
}

// AudioMinutes is the length of the extracted audio (32 kbit/s MP3, see
// ExtractFrames), which speech-to-text APIs bill.
func AudioMinutes(mp3 []byte) float64 { return float64(len(mp3)) * 8 / 32000 / 60 }

// fetchVideo streams a video into a temporary file (analysis.media.video.
// temp_dir) and returns its path; the caller removes it.
func (w *Worker) fetchVideo(ctx context.Context, j core.MediaJob) (string, error) {
	tmp, err := os.CreateTemp(w.Cfg.Video.TempDir, "sb-media-*")
	if err != nil {
		return "", err
	}
	name := tmp.Name()
	err = w.fetch(ctx, j, w.Cfg.MaxBytes, tmp)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}

// video takes a video's frames (at frameSide, but not enlarged past the
// video's own size beyond media.video.frame_side), large > 0 the same ones
// again at that size for the QR reader, and, withAudio, its audio.
func (w *Worker) video(ctx context.Context, j core.MediaJob, path string, large int, withAudio bool) (*Frames, error) {
	vctx, cancel := context.WithTimeout(ctx, w.Cfg.Video.Timeout)
	defer cancel()
	v := w.Cfg.Video
	return extractFrames(vctx, v.FFmpeg, path, v.TempDir, j.DurationMS, v.MaxFrames, w.frameSide(j), v.FrameSide, large, v.MaxSeconds, withAudio)
}

// frames are a video's frames as its request carries them, at media.video.
// frame_side.
func (w *Worker) frames(j core.MediaJob, f *Frames) ([]provider.Image, error) {
	shrink := w.frameSide(j) > w.Cfg.Video.FrameSide
	out := make([]provider.Image, 0, len(f.Images))
	for _, img := range f.Images {
		if shrink {
			var err error
			if img, err = Resize(img, w.Cfg.Video.FrameSide, 0); err != nil {
				return nil, err
			}
		}
		out = append(out, provider.Image{MediaType: "image/jpeg", Data: img})
	}
	return out, nil
}

// call sends the request to the route's provider, or its fallback when the
// primary is unavailable, fails or refuses.
func (w *Worker) call(ctx context.Context, route string, rc config.Route, req provider.Request) (*provider.Response, string, string, bool, error) {
	prov, model, fallback := rc.Provider, rc.Model, false
	hasFallback := rc.FallbackProvider != "" && w.P.Providers.Has(rc.FallbackProvider)
	if !w.P.Providers.Available(prov) && !w.P.Providers.NoCredit(prov) && hasFallback {
		prov, model, fallback = rc.FallbackProvider, rc.FallbackModel, true
		req.Model = model
	}
	resp, err := w.P.Providers.Complete(ctx, prov, req)
	if !fallback && hasFallback && ((err != nil && provider.Retryable(err)) || (err == nil && resp.Refused)) {
		ametrics.Fallbacks.WithLabelValues(route).Inc()
		prov, model, fallback = rc.FallbackProvider, rc.FallbackModel, true
		req.Model = model
		resp, err = w.P.Providers.Complete(ctx, prov, req)
	}
	outcome := "ok"
	if err != nil {
		outcome = "error"
	}
	ametrics.Requests.WithLabelValues(prov, model, core.LaneRealtime, outcome).Inc()
	return resp, prov, model, fallback, err
}

// record writes the provider request (for the budget and cost reports).
func (w *Worker) record(ctx context.Context, id, route, prov, model string, fallback bool, mediaID string, resp *provider.Response, cost float64) {
	ctx, cancel := keep(ctx)
	defer cancel()
	rid, _ := uuid.Parse(id)
	if err := w.P.Store.StartRequest(ctx, store.RequestRow{ID: rid, Route: route, Lane: core.LaneRealtime, Provider: prov, Model: model,
		Fallback: fallback, ContentIDs: []string{"media:" + mediaID}, InputHashes: [][]byte{{}}, EstCostUSD: cost}); err != nil {
		slog.Warn("analysis: media request not recorded", "err", err)
		return
	}
	if err := w.closeRequest(ctx, rid, prov, model, fallback, resp, cost); err != nil {
		slog.Warn("analysis: media request not closed", "err", err)
	}
	countCost(route, model, resp, cost)
}

// closeRequest records a request's answer: its tokens and what it cost.
func (w *Worker) closeRequest(ctx context.Context, id uuid.UUID, prov, model string, fallback bool, resp *provider.Response, cost float64) error {
	_, err := w.P.Store.WriteResults(ctx, nil, store.RequestOutcome{ID: id, Provider: prov, Model: model, Fallback: fallback,
		Usage:   [4]int{resp.Usage.InputTokens, resp.Usage.OutputTokens, resp.Usage.CacheReadTokens, resp.Usage.CacheWriteTokens},
		CostUSD: cost, LatencyMS: int(resp.Latency.Milliseconds())})
	return err
}

func countCost(route, model string, resp *provider.Response, cost float64) {
	ametrics.CostUSD.WithLabelValues(model, route).Add(cost)
	ametrics.Tokens.WithLabelValues(model, route, "input").Add(float64(resp.Usage.InputTokens))
	ametrics.Tokens.WithLabelValues(model, route, "output").Add(float64(resp.Usage.OutputTokens))
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
