package media

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// Old posts' and comments' pictures go through the provider's batch API, at
// half the price (analysis.media.batch, off by default), and their videos
// with media.batch.videos. A worker prepares a file as for a real-time call
// (its faces, its QR codes, its size; a video's frames and speech), writes
// the request into the batch being filled, and takes the next file. Nothing
// is acknowledged before the answer is stored, and nothing of a batch is held
// in memory but the file being added.

// errBatched: the picture is in a batch, and its job leased until the answer
// is stored. errNotBatched: it couldn't be put in one, and its job has been
// dealt with.
var (
	errBatched    = errors.New("media: in a batch")
	errNotBatched = errors.New("media: not put in a batch")
)

// batchWait: the file can't go into a batch yet, or a cover waits for its
// video (coverWaits): it goes back for a while without losing a try.
type batchWait struct {
	For     time.Duration
	Outcome string
}

func (e *batchWait) Error() string { return "media: waits for a batch: " + e.Outcome }

const (
	// batchFillLease is how long a picture stays leased while its batch is
	// filled and sent; a process that dies before that gives it back then.
	batchFillLease = 30 * time.Minute
	// twinRetry and fullRetry are how long a picture waits while the same
	// one is in a batch, and while too many batches are open. One with less
	// than batchMargin to its deadline doesn't wait: once in a batch it is
	// safe. twinSoon is how long while the same file is being read.
	twinRetry   = 30 * time.Minute
	twinSoon    = time.Minute
	fullRetry   = 10 * time.Minute
	batchMargin = 2 * time.Hour
	// A batch is sent sendTries times at most, sendPause apart, then twice
	// that; config.MediaBatchSending is the longest it all takes.
	sendTries = 3
	sendPause = 10 * time.Second
	// recordWithin bounds recording a batch the provider has accepted.
	recordWithin = time.Minute
)

// batches are the batches being filled, by provider and model, and how many
// are open. Pictures and videos of one model share a batch: they have the
// same instructions, and fewer batches are open.
type batches struct {
	mu   sync.Mutex
	cur  map[string]*filling
	open atomic.Int64
}

// filling is a batch of pictures and videos before it is sent.
type filling struct {
	file            *provider.BatchFile
	provider, model string
	route           string // its first request's
	since           time.Time
	requests        []uuid.UUID
	media           []string
	est             map[string]float64 // by route
}

// batcher is a route's batch API, when its provider has one that takes a
// batch from a file.
func (w *Worker) batcher(rc config.Route) (provider.FileBatcher, bool) {
	b, ok := w.P.Providers.Batcher(rc.Provider)
	if !ok {
		return nil, false
	}
	f, ok := b.(provider.FileBatcher)
	return f, ok
}

// inBatch reports whether a file goes into a batch rather than in real time:
// that of an old post or comment, or of one that is no news any more
// (media.batch.after); a video only with media.batch.videos. While the provider's circuit is open it goes the usual
// way, to wait or to the fallback.
func (w *Worker) inBatch(route string, rc config.Route, j core.MediaJob, owner store.Owner) bool {
	if !w.Cfg.Batch.Enabled || route == core.RouteVideo && !w.Cfg.Batch.Videos || j.BatchOff || !j.History && !w.isHistory(j, owner) && !w.noNews(j, owner) {
		return false
	}
	_, ok := w.batcher(rc)
	return ok && w.P.Providers.Available(rc.Provider)
}

// noNews reports whether a picture's post is media.batch.after old, or the
// picture has waited that long when its post's time isn't known.
func (w *Worker) noNews(j core.MediaJob, owner store.Owner) bool {
	since := owner.Published()
	if since.IsZero() {
		since = j.ReceivedAt
	}
	return w.Cfg.Batch.After > 0 && !since.IsZero() && time.Since(since) >= w.Cfg.Batch.After
}

// batchWaits is why a picture can't go into a batch now, or nil.
func (w *Worker) batchWaits(ctx context.Context, j core.MediaJob) (*batchWait, error) {
	if !j.DeleteAfter.IsZero() && time.Until(j.DeleteAfter) < batchMargin {
		return nil, nil
	}
	if w.batches.open.Load() >= int64(w.Cfg.Batch.MaxOpen) {
		return &batchWait{For: fullRetry, Outcome: "batches_full"}, nil
	}
	same, err := w.samePicture(ctx, j)
	if err != nil {
		return nil, err
	}
	twin, err := w.P.Store.MediaTwinInBatch(ctx, j.Sha256, j.MediaID, same)
	if err != nil {
		return nil, err
	}
	if twin {
		return &batchWait{For: twinRetry, Outcome: "waiting_for_twin"}, nil
	}
	return nil, nil
}

// unmeasuredMisses is the share of a batch's requests taken to miss the
// prompt cache until batches of pictures have been measured. The provider
// gives hits in batches on a best-effort basis, 30 to 98% of them, and a miss
// costs more than half the price saves.
const unmeasuredMisses = 0.3

// batchPrice is what a picture in a batch is expected to cost: what the last
// day's cost, when that is more than the estimate from its size. Thousands
// are under way at once and count at this price until they are answered, so
// one that is too low would let the route spend more than its cap.
func (w *Worker) batchPrice(ctx context.Context, route string, price provider.Est) provider.Est {
	m := w.P.Budget.Measure(ctx, route)
	usual := m.BatchUSD
	if usual == 0 {
		usual = max(m.RealtimeUSD/2, price.HitUSD) + unmeasuredMisses*(price.MissUSD-price.HitUSD)
	}
	price.HitUSD = max(price.HitUSD, usual)
	price.MissUSD = max(price.MissUSD, price.HitUSD)
	return price
}

// addToBatch writes a file's request into the batch being filled, and sends
// the batch if that filled it. kept is what its result needs later.
func (w *Worker) addToBatch(ctx context.Context, j core.MediaJob, route string, rc config.Route, req provider.Request, price provider.Est, kept store.MediaBatchContext) error {
	id, err := uuid.Parse(req.ID)
	if err != nil {
		return err
	}
	full, err := w.append(ctx, j, route, rc, id, req, price, kept)
	if err != nil {
		return err
	}
	ametrics.Media.WithLabelValues(j.Kind, "batched").Inc()
	if full != nil {
		w.send(ctx, full)
	}
	return errBatched
}

// append is addToBatch's part under the lock; it returns the batch when it is
// full, and to be sent.
func (w *Worker) append(ctx context.Context, j core.MediaJob, route string, rc config.Route, id uuid.UUID, req provider.Request, price provider.Est, kept store.MediaBatchContext) (*filling, error) {
	b := &w.batches
	b.mu.Lock()
	defer b.mu.Unlock()
	key := rc.Provider + "\x00" + rc.Model
	cur := b.cur[key]
	if cur == nil {
		api, ok := w.batcher(rc)
		if !ok {
			return nil, fmt.Errorf("provider %s has no batch API", rc.Provider)
		}
		file, err := api.NewBatchFile(w.Cfg.Video.TempDir)
		if err != nil {
			slog.Error("analysis: no file for a batch of pictures", "err", err)
			return nil, &batchWait{For: providerRetryAfter, Outcome: "batch_not_written"}
		}
		if b.cur == nil {
			b.cur = map[string]*filling{}
		}
		cur = &filling{file: file, provider: rc.Provider, model: rc.Model, route: route, since: time.Now(), est: map[string]float64{}}
		b.cur[key] = cur
	}
	ok, err := w.P.Store.StartMediaBatchRequest(ctx, store.RequestRow{ID: id, Route: route, Lane: core.LaneBatch,
		Provider: rc.Provider, Model: rc.Model, ContentIDs: []string{"media:" + j.MediaID}, InputHashes: [][]byte{{}},
		EstCostUSD: price.HitUSD, EstMaxUSD: price.MissUSD}, j.MediaID, kept, batchFillLease)
	if err != nil {
		return nil, err
	}
	if !ok {
		// Its file was deleted, or its account erased, meanwhile.
		return nil, errNotBatched
	}
	if err := cur.file.Add(req); err != nil {
		slog.Error("analysis: picture not written into its batch; it comes back later", "media", j.MediaID, "err", err)
		ametrics.Media.WithLabelValues(j.Kind, "batch_not_written").Inc()
		if rerr := w.P.Store.ReleaseMediaBatch(context.WithoutCancel(ctx), []uuid.UUID{id}, []string{j.MediaID}, err.Error(), providerRetryAfter); rerr != nil {
			slog.Error("analysis: media job not released", "media", j.MediaID, "err", rerr)
		}
		return nil, errNotBatched
	}
	w.P.Budget.Add(route, price.HitUSD)
	cur.requests, cur.media = append(cur.requests, id), append(cur.media, j.MediaID)
	cur.est[route] += price.HitUSD
	if cur.file.Len() < w.Cfg.Batch.MaxRequests && cur.file.Size() < w.Cfg.Batch.MaxBytes {
		return nil, nil
	}
	delete(b.cur, key)
	return cur, nil
}

// SendBatch sends the batches being filled whose first file was added at
// least after ago.
func (w *Worker) SendBatch(ctx context.Context, after time.Duration) {
	var due []*filling
	w.batches.mu.Lock()
	for key, b := range w.batches.cur {
		if time.Since(b.since) >= after {
			due = append(due, b)
			delete(w.batches.cur, key)
		}
	}
	w.batches.mu.Unlock()
	for _, b := range due {
		w.send(ctx, b)
	}
}

// send sends a batch and records it, or gives its pictures back. When the pod
// is told to stop it still has storeWithin for it.
func (w *Worker) send(ctx context.Context, b *filling) {
	defer func() { _ = b.file.Close() }()
	if len(b.requests) == 0 {
		return
	}
	kept, cancel := keep(ctx)
	defer cancel()
	var id string
	var err error
	for try := range sendTries {
		if try > 0 {
			select {
			case <-kept.Done():
			case <-time.After(time.Duration(try) * sendPause):
			}
		}
		if kept.Err() != nil {
			err = kept.Err()
			break
		}
		id, err = b.file.Submit(kept)
		w.P.Providers.Observe(b.provider, err)
		if err == nil || !provider.Retryable(err) {
			break
		}
		slog.Warn("analysis: batch of pictures not sent", "try", try+1, "requests", len(b.requests), "err", err)
	}
	if err != nil {
		w.giveBack(ctx, b, err)
		return
	}
	n := float64(len(b.requests))
	ametrics.Requests.WithLabelValues(b.provider, b.model, core.LaneBatch, "submitted").Add(n)
	w.batches.open.Add(1)
	rctx, stop := context.WithTimeout(context.WithoutCancel(ctx), recordWithin)
	defer stop()
	for wait := time.Second; ; wait *= 2 {
		if err = w.P.Store.MediaBatchSent(rctx, id, b.provider, b.model, b.route, b.requests, b.media, w.P.Cfg.Batch.Lease); err == nil {
			break
		}
		select {
		case <-rctx.Done():
			// Paid for, but its answers can't be found: its pictures are
			// read again once their lease ends.
			slog.Error("analysis: batch of pictures sent but not recorded; its pictures are read again", "batch", id, "requests", len(b.requests), "err", err)
			return
		case <-time.After(wait):
		}
	}
	slog.Info("analysis: batch of pictures sent", "batch", id, "model", b.model, "requests", len(b.requests), "mib", b.file.Size()>>20)
}

// giveBack returns the pictures of a batch that couldn't be sent.
func (w *Worker) giveBack(ctx context.Context, b *filling, cause error) {
	ametrics.Requests.WithLabelValues(b.provider, b.model, core.LaneBatch, "submit_error").Add(float64(len(b.requests)))
	for route, usd := range b.est {
		w.P.Budget.Add(route, -usd)
	}
	delay := providerRetryAfter
	switch {
	case ctx.Err() != nil:
		delay = 0
	case !provider.Retryable(cause):
		delay = fullRetry
	}
	slog.Error("analysis: batch of pictures given back, not sent", "requests", len(b.requests), "err", cause)
	if err := w.P.Store.ReleaseMediaBatch(context.WithoutCancel(ctx), b.requests, b.media, "batch submit: "+cause.Error(), delay); err != nil {
		slog.Error("analysis: pictures of a batch not released; they come back when their lease ends", "requests", len(b.requests), "err", err)
	}
}

// runBatches sends the batches that have waited media.batch.max_wait and
// collects the finished ones, until ctx ends; collecting goes on with the
// setting off, so turning it off loses nothing. The returned func waits for
// both and sends what is left.
func (w *Worker) runBatches(ctx context.Context) func() {
	if rc := w.P.Cfg.Routes[core.RouteImage]; w.Cfg.Batch.Enabled {
		if _, ok := w.batcher(rc); !ok {
			slog.Warn("analysis: media.batch is on, but the image route's provider has no batch API: old pictures go in real time", "provider", rc.Provider)
		}
	}
	every := func(d time.Duration, f func()) {
		t := time.NewTicker(d)
		defer t.Stop()
		for {
			f()
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		every(5*time.Second, func() { w.SendBatch(ctx, w.Cfg.Batch.MaxWait) })
	}()
	go func() {
		defer wg.Done()
		every(max(w.P.Cfg.Batch.PollEvery, time.Second), func() {
			if err := w.PollBatches(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("analysis: batches of pictures", "err", err)
			}
		})
	}()
	return func() {
		wg.Wait()
		w.SendBatch(ctx, 0)
	}
}

// PollBatches collects the finished batches of pictures.
func (w *Worker) PollBatches(ctx context.Context) error {
	open, pictures, err := w.P.Store.MediaBatches(ctx)
	if err != nil {
		return err
	}
	w.batches.open.Store(open)
	ametrics.MediaBatches.Set(float64(open))
	ametrics.MediaInBatch.Set(float64(pictures))
	if open == 0 {
		return nil
	}
	return w.P.CollectBatches(ctx, pipeline.BatchKind{Claim: w.P.Store.ClaimMediaBatches, Result: w.batchResult, WaitForAPI: true,
		Collected: func() { w.batches.open.Add(-1) },
		Missing: func(ctx context.Context, id uuid.UUID) error {
			req, err := w.P.Store.Request(ctx, id)
			if err != nil {
				return err
			}
			return w.alone(ctx, req, "no result in batch", true)
		}})
}

// batchResult stores the answer about one picture of a batch.
func (w *Worker) batchResult(ctx context.Context, r provider.BatchResult) error {
	id, err := uuid.Parse(r.ID)
	if err != nil {
		slog.Warn("analysis: batch result with a foreign id", "id", r.ID)
		return nil
	}
	req, err := w.P.Store.Request(ctx, id)
	if err != nil {
		return err
	}
	if req.Status != "submitted" {
		return nil // already handled (a poll after a crash)
	}
	if r.Err != nil {
		ametrics.Requests.WithLabelValues(req.Provider, req.Model, core.LaneBatch, "error").Inc()
		if errors.Is(r.Err, provider.ErrNoCredit) {
			// Not the picture's fault: it stays at the batches' price.
			return w.P.Store.ReleaseMediaBatch(ctx, []uuid.UUID{id}, []string{pictureOf(req)}, r.Err.Error(), creditHold)
		}
		return w.alone(ctx, req, r.Err.Error(), true)
	}
	stored, err := w.storeBatched(ctx, req, r.Response)
	if err != nil {
		return err
	}
	// The answer is paid for, whatever became of it. The request is closed
	// last: until then the batch's next try finds it again.
	cost := w.P.Pricing.Cost(req.Model, r.Response.Usage, true)
	if err := w.closeRequest(ctx, id, req.Provider, req.Model, false, r.Response, cost); err != nil {
		return err
	}
	ametrics.Requests.WithLabelValues(req.Provider, req.Model, core.LaneBatch, "ok").Inc()
	countCost(req.Route, req.Model, r.Response, cost)
	if stored != "" {
		ametrics.Media.WithLabelValues(stored, "analyzed").Inc()
	}
	return nil
}

// storeBatched stores a picture's result, as a real-time answer's, and
// returns the picture's kind; "" when there was nothing to store: it has a
// result already, was erased, or goes alone because the answer can't be used.
func (w *Worker) storeBatched(ctx context.Context, req *store.SentRequest, resp *provider.Response) (string, error) {
	m, ok, err := w.P.Store.MediaOfBatch(ctx, pictureOf(req))
	if err != nil || !ok || !m.Open {
		return "", err
	}
	j := m.Job
	if resp.Refused {
		// The fallback, when there is one, is asked in real time.
		if rc := w.P.Cfg.Routes[req.Route]; rc.FallbackProvider != "" && w.P.Providers.Has(rc.FallbackProvider) {
			return "", w.alone(ctx, req, "refused", false)
		}
		if err := w.P.Store.FinishMedia(ctx, store.MediaResult{Job: j, Consumer: w.Cfg.Consumer, SkipReason: "refused:" + req.Model}); err != nil {
			return "", err
		}
		if m.Context.Cover != "" { // read alone then
			return j.Kind, w.P.Store.ReleaseMedia(ctx, m.Context.Cover, 0)
		}
		return j.Kind, nil
	}
	mr, err := w.described(j, req.Route, m.Context.PromptVersion, resp.Text, m.Context.Codes)
	if err != nil {
		return "", w.alone(ctx, req, err.Error(), false)
	}
	cost := w.P.Pricing.Cost(req.Model, resp.Usage, true)
	if v := m.Context.Speech; v != nil {
		v.Into(&mr)
		cost += v.USD
	}
	var with *core.MediaJob
	if m.Context.Cover != "" {
		c, ok, err := w.P.Store.MediaOfBatch(ctx, m.Context.Cover)
		if err != nil {
			return "", err
		}
		if ok && c.Open {
			with = &c.Job
		}
	}
	owner, err := w.P.Store.OwnerContext(ctx, j.OwnerContentID)
	if err != nil {
		return "", err
	}
	ownerAt := owner.CreatedAt
	if ownerAt.IsZero() {
		ownerAt = time.Now().UTC()
	}
	err = w.P.Store.FinishMedia(ctx, store.MediaResult{Job: j, Result: mr, OwnerTime: ownerAt, Consumer: w.Cfg.Consumer,
		CostUSD: cost, Cover: with,
		Prov: core.Provenance{Provider: req.Provider, Model: req.Model, PromptVersion: m.Context.PromptVersion,
			TaxonomyVersion: m.Context.TaxonomyVersion, SchemaVersion: m.Context.SchemaVersion, Route: req.Route, Lane: core.LaneBatch,
			AnalyzedAt: time.Now().UTC(), RequestID: req.ID.String()}})
	if err == nil {
		countCover(with)
	}
	return j.Kind, err
}

// alone sends a picture whose batch gave no usable answer to be read in real
// time.
func (w *Worker) alone(ctx context.Context, req *store.SentRequest, reason string, unanswered bool) error {
	if err := w.P.Store.MediaAlone(ctx, req.ID, pictureOf(req), reason, unanswered); err != nil {
		return err
	}
	ametrics.Media.WithLabelValues(req.Route, "batch_failed").Inc()
	return nil
}

// pictureOf is the media ID a batch's request carries.
func pictureOf(req *store.SentRequest) string {
	if len(req.ContentIDs) == 0 {
		return ""
	}
	return strings.TrimPrefix(req.ContentIDs[0], "media:")
}
