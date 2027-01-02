// Package ingest reads the input topics in batches and writes them to the
// analysis store: content items (queued for analysis), media announcements
// (media jobs) and erasures. Offsets are committed only after the batch is
// stored, so a crash replays at most one batch, which the store's
// idempotency absorbs.
package ingest

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/adapter"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/dialect"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/location"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/kafka"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// Part is which of the input topics a consumer reads. Two consumers of one
// group, one for each part, share the topics between them: a wave of comments
// then holds up nothing but comments (analysis.ingest.comments_apart).
type Part string

const (
	// PartAll: every topic.
	PartAll Part = "all"
	// PartFirst: everything but the comments and their counts.
	PartFirst Part = "first"
	// PartComments: the comments and their counts.
	PartComments Part = "comments"
)

// Consumer is the ingest consumer.
type Consumer struct {
	cl       *kgo.Client // from Run on
	opts     []kgo.Opt
	after    <-chan struct{}
	joined   chan struct{} // closed once it is in the group
	part     Part
	workers  int
	prefix   string
	dec      adapter.Decoder
	store    *store.Store
	plan     store.Planner
	consumer string // media ack consumer name
	media    bool
	maxBatch int
	linger   time.Duration
	// gate pauses the comment topics (paused) while the queue is full;
	// postGate, at a much higher cap, the post topics (postsPaused).
	gate        *Gate
	content     []string
	paused      bool
	postGate    *Gate
	posts       []string
	postsPaused bool
	// hold: comments aren't paused; paused (the old ones) and sampleHeld (all)
	// then say which ones of the sample are held unread (planned). sampleHeld
	// is sampleGate's answer, or postsPaused without one.
	hold       bool
	sampleGate *Gate
	sampleHeld bool
	// holdOld says of an old comment that the sample may not read it, however
	// short the queue is; nil: only while paused.
	holdOld func(*core.Item) bool
	// location, when set (analysis.location.enabled), reads every item's
	// author's display name for where they are from (D-101).
	location *location.Lists
	// past, when set (analysis.past_readings.apply), gives the items that
	// came in the readings held from before this database began.
	past func(ctx context.Context, ids []string) error
}

// Config configures the consumer.
type Config struct {
	Kafka    kafka.ClientConfig
	Group    string
	Decoder  adapter.Decoder
	Store    *store.Store
	Plan     store.Planner
	Media    bool   // consume media announcements
	Consumer string // media ack consumer name
	// MaxBatch is the most records a worker stores at once.
	MaxBatch int
	Linger   time.Duration
	// Part is which topics it reads ("" = all). Consumers of different parts
	// belong to the same Group, so a topic's offsets stay where they are.
	Part Part
	// Workers store a batch at once, each the records of its own keys: a
	// post's comments and counts carry its key, so they stay with one worker
	// and in their order. Each worker holds a database connection. 0 = 1.
	Workers int
	// After, when set, is the reader that joins the group first (Joined). A
	// group takes nobody in while one of its readers stores a batch: with the
	// comments in first, posts would wait for their first batch at every start.
	After *Consumer
	// Gate, when set, pauses the comment topics while the analysis queue is
	// full; media announcements and erasures keep flowing. PostGate, when
	// set, pauses the post topics at its own, much higher cap.
	Gate     *Gate
	PostGate *Gate
	// HoldComments: while Gate is full the comment topics go on, and old
	// comments of the sample are held unread; while PostGate is, all of the
	// sample (analysis.backpressure.hold_comments). SampleGate, when set,
	// decides that last part in PostGate's place, which then counts posts
	// only (max_waiting_posts).
	HoldComments bool
	SampleGate   *Gate
	// HoldOld, when set with HoldComments, says which old comments of the sample
	// are held unread whatever Gate says (analysis.comments.old_waiting).
	HoldOld func(*core.Item) bool
	// Location, when set, reads every item's author's display name for
	// where they are from (analysis.location, D-101), before the sample.
	Location *location.Lists
	// Past, when set, is called with the IDs of the items stored, once they
	// are queued: those with a past reading take it (analysis.past_readings).
	Past func(ctx context.Context, ids []string) error
}

// topicsOf are the topics a part reads; PartFirst and PartComments together
// read what PartAll does, each topic once.
func topicsOf(dec adapter.Decoder, media bool, part Part) []string {
	ts := dec.ItemTopics()
	if media {
		ts = append(ts, dec.MediaTopics()...)
	}
	// The candidate scores' inputs (analysis.candidates.enabled): few
	// records, never paused.
	ts = append(ts, dec.CandidateTopics()...)
	// The comments' counts (analysis.comments.metrics_topic): they only
	// rank comments, never paused.
	ts = append(ts, dec.MetricsTopics()...)
	if part == PartAll {
		return ts
	}
	comments := append(dec.CommentTopics(), dec.MetricsTopics()...)
	return slices.DeleteFunc(ts, func(t string) bool { return slices.Contains(comments, t) != (part == PartComments) })
}

// handover is how long the group waits, when a reader joins or leaves, for the
// others to finish the batch they are storing (Kafka's default is a minute):
// with two readers there is always another one, and one that takes longer than
// this is thrown out and its batch read again.
const handover = 5 * time.Minute

// joinWait is how long a reader waits for the one before it (Config.After): one
// whose topics don't exist yet never joins, and mustn't hold up the comments.
const joinWait = time.Minute

// New creates the consumer over the decoder's topics.
func New(cfg Config) (*Consumer, error) {
	if cfg.Part == "" {
		cfg.Part = PartAll
	}
	base := topicsOf(cfg.Decoder, cfg.Media, cfg.Part)
	if len(base) == 0 {
		return nil, fmt.Errorf("ingest: no input topics for the part %q (analysis.inputs)", cfg.Part)
	}
	ts := make([]string, len(base))
	for i, t := range base {
		ts[i] = cfg.Kafka.TopicPrefix + t
	}
	opts := cfg.Kafka.Opts()
	if cfg.Part != PartAll {
		opts = append(opts, kgo.RebalanceTimeout(handover))
	}
	opts = append(opts,
		kgo.ConsumerGroup(cfg.Kafka.TopicPrefix+cfg.Group),
		kgo.ConsumeTopics(ts...),
		kgo.DisableAutoCommit(),
		kgo.BlockRebalanceOnPoll(),
		kgo.Balancers(kgo.CooperativeStickyBalancer()),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.FetchMaxWait(500*time.Millisecond),
	)
	if err := kgo.ValidateOpts(opts...); err != nil {
		return nil, fmt.Errorf("ingest: %w", err)
	}
	if cfg.MaxBatch <= 0 {
		cfg.MaxBatch = 2000
	}
	if cfg.Linger <= 0 {
		cfg.Linger = 500 * time.Millisecond
	}
	cfg.Workers = max(cfg.Workers, 1)
	// While the queue is full only comments wait (11 Nov): posts are few,
	// and their media waits for them (analysis.media.owner_wait).
	content := make([]string, 0, len(cfg.Decoder.CommentTopics()))
	for _, t := range cfg.Decoder.CommentTopics() {
		content = append(content, cfg.Kafka.TopicPrefix+t)
	}
	posts := make([]string, 0, len(cfg.Decoder.PostTopics()))
	for _, t := range cfg.Decoder.PostTopics() {
		posts = append(posts, cfg.Kafka.TopicPrefix+t)
	}
	var after <-chan struct{}
	if cfg.After != nil {
		after = cfg.After.joined
	}
	return &Consumer{opts: opts, after: after, joined: make(chan struct{}), part: cfg.Part, workers: cfg.Workers, prefix: cfg.Kafka.TopicPrefix, dec: cfg.Decoder, store: cfg.Store, plan: cfg.Plan,
		consumer: cfg.Consumer, media: cfg.Media, maxBatch: cfg.MaxBatch * cfg.Workers, linger: cfg.Linger,
		gate: cfg.Gate, content: content, postGate: cfg.PostGate, posts: posts, hold: cfg.HoldComments, sampleGate: cfg.SampleGate, holdOld: cfg.HoldOld, location: cfg.Location, past: cfg.Past}, nil
}

// join starts the client, which joins the group by itself, once the reader
// before it is in. It reports false when ctx ended first.
func (c *Consumer) join(ctx context.Context) (bool, error) {
	if c.after != nil {
		select {
		case <-c.after:
		case <-time.After(joinWait):
			slog.Warn("ingest: the reader before this one isn't in the group yet; going on without it", "part", c.part, "waited", joinWait)
		case <-ctx.Done():
			return false, nil
		}
	}
	cl, err := kgo.NewClient(c.opts...)
	if err != nil {
		return false, fmt.Errorf("ingest: %w", err)
	}
	c.cl = cl
	return true, nil
}

// Run consumes until ctx ends.
func (c *Consumer) Run(ctx context.Context) error {
	if ok, err := c.join(ctx); !ok {
		return err
	}
	defer c.cl.Close()
	in := false
	for {
		c.backpressure(ctx)
		var recs []*kgo.Record
		deadline := time.Now().Add(c.linger)
		for len(recs) < c.maxBatch {
			pctx, cancel := context.WithDeadline(ctx, deadline)
			f := c.cl.PollRecords(pctx, c.maxBatch-len(recs))
			cancel()
			if ctx.Err() != nil {
				c.cl.AllowRebalance()
				return nil
			}
			f.EachError(func(t string, p int32, err error) {
				if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
					slog.Warn("ingest: fetch error", "topic", t, "partition", p, "err", err)
				}
			})
			recs = append(recs, f.Records()...)
			if time.Now().After(deadline) || (len(recs) > 0 && f.NumRecords() == 0) {
				break
			}
		}
		if _, generation := c.cl.GroupMetadata(); !in && generation > 0 {
			in = true
			close(c.joined)
		}
		if len(recs) == 0 {
			ametrics.IngestDelay.WithLabelValues(string(c.part)).Set(0)
			c.cl.AllowRebalance()
			continue
		}
		if !c.flushAll(ctx, recs) {
			c.cl.AllowRebalance()
			return nil
		}
		if err := c.cl.CommitRecords(ctx, recs...); err != nil {
			slog.Warn("ingest: commit failed", "err", err)
		}
		c.cl.AllowRebalance()
	}
}

// flushAll stores a batch, its workers at once, and reports whether all of it
// is stored: only then may its offsets be committed. It gives up only when ctx
// ends.
func (c *Consumer) flushAll(ctx context.Context, recs []*kgo.Record) bool {
	part := string(c.part)
	oldest := recs[0].Timestamp
	for _, r := range recs {
		if r.Timestamp.Before(oldest) {
			oldest = r.Timestamp
		}
	}
	ametrics.IngestDelay.WithLabelValues(part).Set(max(time.Since(oldest), 0).Seconds())
	start := time.Now()
	var failed atomic.Bool
	var wg sync.WaitGroup
	for _, share := range shares(recs, c.workers) {
		wg.Go(func() {
			if !c.flushShare(ctx, share) {
				failed.Store(true)
			}
		})
	}
	wg.Wait()
	if failed.Load() {
		return false
	}
	ametrics.IngestStore.WithLabelValues(part).Add(time.Since(start).Seconds())
	ametrics.IngestRecords.WithLabelValues(part).Add(float64(len(recs)))
	return true
}

// flushShare stores one worker's share, trying again until it is stored or
// ctx ends. What the other workers stored stays stored.
func (c *Consumer) flushShare(ctx context.Context, recs []*kgo.Record) bool {
	for {
		err := c.Flush(ctx, recs)
		if err == nil {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		// Never commit past unstored records: retry the same batch.
		ametrics.IngestRetries.WithLabelValues(string(c.part)).Inc()
		slog.Error("ingest: batch failed; retrying", "part", c.part, "records", len(recs), "err", err)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(2 * time.Second):
		}
	}
}

// shares splits a batch over n workers by the records' keys, each share in the
// batch's order. Comments and their counts are keyed by their post
// (registry/topics.yaml), so a post's records are all in one share.
func shares(recs []*kgo.Record, n int) [][]*kgo.Record {
	if n <= 1 {
		return [][]*kgo.Record{recs}
	}
	by := make([][]*kgo.Record, n)
	for _, r := range recs {
		h := fnv.New32a()
		_, _ = h.Write(r.Key)
		i := int(h.Sum32() % uint32(n)) // #nosec G115 -- n is a small setting
		by[i] = append(by[i], r)
	}
	return slices.DeleteFunc(by, func(s []*kgo.Record) bool { return len(s) == 0 })
}

// backpressure pauses the comment topics while the gate says the queue is
// full, and resumes them once it has room. Paused records stay in Kafka;
// posts, media announcements and erasures keep flowing. With hold, comments
// keep flowing too, and those with no room are held unread (planned).
func (c *Consumer) backpressure(ctx context.Context) {
	c.postBackpressure(ctx)
	c.sampleHeld = c.postsPaused
	if c.sampleGate != nil {
		was := c.sampleGate.full
		if c.sampleHeld = c.sampleGate.Full(ctx); c.sampleHeld != was {
			slog.Warn("ingest: the sample's new comments, held unread too while the analysis queue is at its post cap", "held", c.sampleHeld,
				"max", c.sampleGate.Max, "resume_at", c.sampleGate.Resume)
		}
	}
	if c.gate == nil {
		return
	}
	full := c.gate.Full(ctx)
	if full == c.paused {
		return
	}
	c.paused = full
	if c.hold {
		if full {
			ametrics.CommentsHolding.Set(1)
			slog.Warn("ingest: analysis queue full; old comments of the sample are held unread", "max", c.gate.Max, "resume_at", c.gate.Resume)
		} else {
			ametrics.CommentsHolding.Set(0)
			slog.Info("ingest: analysis queue has room again; old comments of the sample are queued")
		}
		return
	}
	if full {
		c.cl.PauseFetchTopics(c.content...)
		ametrics.IngestPaused.Set(1)
		slog.Warn("ingest: analysis queue full; new comments wait in Kafka", "max", c.gate.Max, "resume_at", c.gate.Resume)
		return
	}
	c.cl.ResumeFetchTopics(c.content...)
	ametrics.IngestPaused.Set(0)
	slog.Info("ingest: analysis queue has room again; comments resume")
}

// planned is the pipeline's plan, and whether the queue has no room for the
// comment should only the sample read it: at the comment cap the old ones
// wait behind everything anyway, at the post cap nothing of the sample fits.
func (c *Consumer) planned(it *core.Item) store.Plan {
	pl := c.plan(it)
	old := pl.Priority == core.PriorityHistory
	pl.NoRoom = c.hold && it.Kind != core.KindPost && (c.sampleHeld || old && (c.paused || c.holdOld != nil && c.holdOld(it)))
	return pl
}

// postBackpressure pauses the post topics at the post gate's much higher
// cap: a safety valve against one collector's backfill.
func (c *Consumer) postBackpressure(ctx context.Context) {
	if c.postGate == nil || len(c.posts) == 0 {
		return
	}
	full := c.postGate.Full(ctx)
	if full == c.postsPaused {
		return
	}
	c.postsPaused = full
	if full {
		c.cl.PauseFetchTopics(c.posts...)
		ametrics.IngestPostsPaused.Set(1)
		slog.Warn("ingest: at the post cap; new posts wait in Kafka too", "max", c.postGate.Max, "resume_at", c.postGate.Resume)
		return
	}
	c.cl.ResumeFetchTopics(c.posts...)
	ametrics.IngestPostsPaused.Set(0)
	slog.Info("ingest: under the post cap again; posts resume")
}

// Flush stores one batch: items first, then media jobs, then erasures, so
// an erasure in the same batch also removes the items before it.
func (c *Consumer) Flush(ctx context.Context, recs []*kgo.Record) error {
	var (
		items    []*core.Item
		media    []*core.MediaJob
		gone     []*core.MediaGone
		erasures []*core.Erasure
		accounts []core.AccountProfile
		cands    []core.Candidate
		counts   []core.CommentCounts
	)
	for _, r := range recs {
		topic := strings.TrimPrefix(r.Topic, c.prefix)
		if len(r.Value) == 0 {
			// A tombstone: the collector withdrew the key, as for an erased
			// account. What is stored stays; erasing it is
			// lifecycle.erasure.v1's (ErasePersonal).
			ametrics.Tombstones.WithLabelValues(topic).Inc()
			continue
		}
		evs, err := c.dec.Decode(topic, r.Value)
		if err != nil {
			// Logged with position only: a payload holds personal data.
			slog.Error("ingest: undecodable record skipped", "topic", r.Topic, "partition", r.Partition, "offset", r.Offset, "err", err)
			ametrics.Undecodable.WithLabelValues(topic).Inc()
			continue
		}
		for _, e := range evs {
			switch {
			case e.Item != nil:
				items = append(items, e.Item)
			case e.Media != nil:
				media = append(media, e.Media)
			case e.MediaGone != nil:
				gone = append(gone, e.MediaGone)
			case e.Erasure != nil:
				erasures = append(erasures, e.Erasure)
			case e.Account != nil:
				accounts = append(accounts, *e.Account)
			case e.Candidate != nil:
				// The score goes out keyed as the record came in.
				if len(r.Key) > 0 {
					e.Candidate.Key = string(r.Key)
				}
				cands = append(cands, *e.Candidate)
			case e.Counts != nil:
				counts = append(counts, *e.Counts)
			}
		}
	}
	if c.location != nil {
		readAuthorNames(c.location, items)
	}
	// One store call per platform, so items_ingested_total counts each
	// item under its own platform (a batch can mix collectors).
	for _, group := range byPlatform(items) {
		st, err := c.store.Ingest(ctx, group, c.planned)
		if err != nil {
			return fmt.Errorf("items: %w", err)
		}
		platform := group[0].Platform
		for k, v := range map[string]int{"new": st.New, "edited": st.Edited, "unchanged": st.Unchanged, "new_files": st.NewFiles, "skipped": st.Skipped, "adopted": st.Adopted,
			"deleted": st.Deleted, "redacted": st.Redacted, "suppressed": st.Suppressed, "not_sampled": st.NotSampled,
			"stale": st.Stale, "refiled": st.Refiled, "moved": st.Moved} {
			if v > 0 {
				ametrics.Ingested.WithLabelValues(platform, k).Add(float64(v))
			}
		}
		if st.LeftOut > 0 {
			ametrics.CommentsLeftOut.WithLabelValues(platform).Add(float64(st.LeftOut))
		}
		for outcome, v := range map[string]int64{"looked": st.Names.Comments, "named": st.Names.Named, "extra": st.Names.Extra} {
			if v > 0 {
				ametrics.NamesComments.WithLabelValues(outcome).Add(float64(v))
			}
		}
		if st.NamesNew > 0 {
			ametrics.NamesReads.WithLabelValues("new").Add(float64(st.NamesNew))
		}
		for selection, v := range st.Light {
			ametrics.CommentsLight.WithLabelValues(platform, selection).Add(float64(v))
		}
		for reason, v := range st.Reads {
			if v > 0 {
				ametrics.CommentReads.WithLabelValues(platform, reason).Add(float64(v))
			}
		}
		for outcome, v := range map[string]int{"counted": st.Audience.Counted, "repeated": st.Audience.Repeated, "old": st.Audience.Old} {
			if v > 0 {
				ametrics.AudienceComments.WithLabelValues(outcome).Add(float64(v))
			}
		}
		for code, v := range st.Labels {
			ametrics.DialectLabels.WithLabelValues(dialect.ValueName(code)).Add(float64(v))
		}
		if st.Audience.Filled > 0 {
			ametrics.DialectFilled.WithLabelValues().Add(float64(st.Audience.Filled))
		}
	}
	// Comments' counts without their text: they rank the comments
	// (analysis.comments.always_top; ignored when it is 0).
	if len(counts) > 0 {
		n, err := c.store.UpsertCommentCounts(ctx, counts)
		if err != nil {
			return fmt.Errorf("comment counts: %w", err)
		}
		ametrics.CommentCounts.WithLabelValues().Add(float64(n))
	}
	// Files announced before their post (or comment) wait for it
	// (analysis.media.owner_wait): now that it is stored, they go ahead. A
	// failed wake only delays them: they come back on their own.
	if len(items) > 0 {
		ids := make([]string, 0, len(items))
		for _, it := range items {
			ids = append(ids, it.ContentID)
		}
		if c.past != nil {
			// A failure costs nothing but money: they stay queued, and the
			// next sweep finds them.
			if err := c.past(ctx, ids); err != nil {
				slog.Warn("ingest: past readings not taken", "err", err)
			}
		}
		if _, err := c.store.WakeMediaOf(ctx, ids); err != nil {
			slog.Warn("ingest: media waiting for their posts not woken", "err", err)
		}
		// The accounts' own pictures, announced before their first post: from
		// now on they go before the commenters' (analysis.media.pages_first).
		sources := map[string]bool{}
		for _, it := range items {
			sources[it.SourceID] = true
		}
		n, err := c.store.WakePageMedia(ctx, slices.Sorted(maps.Keys(sources)))
		if err != nil {
			slog.Warn("ingest: pages' own pictures not woken", "err", err)
		}
		ametrics.MediaPagePictures.WithLabelValues("moved_up").Add(float64(n))
	}
	if len(media) > 0 {
		// An announcement without a media ID, bucket or key can't be
		// fetched: InsertMediaJobs skips it. Count it, so a collector that
		// leaves the location out is seen, not silently dropped.
		unlocated := 0
		for _, j := range media {
			if j.MediaID == "" || j.Bucket == "" || j.Key == "" {
				unlocated++
				ametrics.Media.WithLabelValues(j.Kind, "no_location").Inc()
			}
		}
		if unlocated > 0 {
			slog.Warn("ingest: media announcements without a file location skipped", "count", unlocated, "of", len(media))
		}
		if _, err := c.store.InsertMediaJobs(ctx, media, c.consumer); err != nil {
			return fmt.Errorf("media: %w", err)
		}
	}
	// After the announcements: a file announced and deleted in one batch
	// isn't waited for.
	if len(gone) > 0 {
		n, err := c.store.MediaGone(ctx, gone)
		if err != nil {
			return fmt.Errorf("media deleted: %w", err)
		}
		if n > 0 {
			slog.Info("analysis: media files deleted before analysis", "jobs", n)
		}
	}
	// Profiles before candidates: a candidate and its account's profile in
	// one batch are scored with the bio. Both before erasures, which
	// remove them.
	if len(accounts) > 0 {
		n, err := c.store.UpsertAccountProfiles(ctx, accounts)
		if err != nil {
			return fmt.Errorf("accounts: %w", err)
		}
		ametrics.CandidatesRecv.WithLabelValues("account").Add(float64(n))
	}
	if len(cands) > 0 {
		n, err := c.store.UpsertCandidates(ctx, cands)
		if err != nil {
			return fmt.Errorf("candidates: %w", err)
		}
		ametrics.CandidatesRecv.WithLabelValues("candidate").Add(float64(n))
	}
	for _, e := range erasures {
		stats, err := c.store.Erase(ctx, *e, c.consumer)
		if err != nil {
			return fmt.Errorf("erasure %s: %w", e.RequestID, err)
		}
		ametrics.Erasures.WithLabelValues(e.Subject).Inc()
		slog.Info("analysis: erasure event", "request", e.RequestID, "subject", e.Subject, "stats", stats)
	}
	return nil
}

// byPlatform splits items by platform, in the order each platform first
// appears, keeping each platform's items in their order. Items of
// different platforms never share a thread.
func byPlatform(items []*core.Item) [][]*core.Item {
	var order []string
	groups := map[string][]*core.Item{}
	for _, it := range items {
		if _, ok := groups[it.Platform]; !ok {
			order = append(order, it.Platform)
		}
		groups[it.Platform] = append(groups[it.Platform], it)
	}
	out := make([][]*core.Item, len(order))
	for i, p := range order {
		out[i] = groups[p]
	}
	return out
}

// readAuthorNames reads each item's author's display name and handle, as the
// record carries them, for where they are from (D-101). Only the observations
// are kept; an item without its author's name changes nothing.
func readAuthorNames(l *location.Lists, items []*core.Item) {
	for _, it := range items {
		if it.AuthorID == "" {
			continue
		}
		for _, a := range it.Accounts {
			if a.ID == it.AuthorID && a.DisplayName != "" {
				it.AuthorNameRead, it.AuthorLocation = true, l.Name(a.DisplayName, a.Handle)
				break
			}
		}
	}
}
