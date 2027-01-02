// Package app wires the analysis service's components from the config;
// cmd/sb-analysis runs them and the end-to-end tests reuse the wiring.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/minio/minio-go/v7"
	"github.com/redis/go-redis/v9"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/adapter"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/bots"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/candidates"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/curate"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/discover"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/embed"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/faceactions"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/faces"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/holds"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ingest"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/keywords"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/location"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/media"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/places"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/kafka"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/ratelimit"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/run"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/s3x"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/registry"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/relay"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// Roles a process can run.
var Roles = []string{"ingest", "pipeline", "media", "relay", "rollup", "embed", "vectors"}

// App holds the wired components.
type App struct {
	Cfg      *config.Config
	DB       *pgxpool.Pool
	Store    *store.Store
	Pipeline *pipeline.Pipeline
	Kafka    kafka.ClientConfig
	S3       *minio.Client
	// Objects, when set, is where the media role reads files instead of
	// S3 (tests).
	Objects media.Objects
	// Crops, when set, is where the media role keeps face crops instead of
	// analysis.faces.bucket (tests).
	Crops    media.Crops
	Producer *kafka.Producer
	// File is the taxonomy file: the fixed list, or the seed of the
	// dynamic one.
	File *taxonomy.Taxonomy
	// depth is queueDepth's count, shared by all that ask.
	depth func(context.Context) (int64, error)
}

// queueDepth is how many items wait for analysis. The readers' gates, the
// ranking and the old top comments all ask for it, and one count, of the whole
// list, serves them for analysis.backpressure.check_every.
func (a *App) queueDepth(ctx context.Context) (int64, error) {
	if a.depth == nil {
		return a.Store.QueueDepth(ctx)
	}
	return a.depth(ctx)
}

// New wires the store, providers, taxonomy, registry and pipeline. db must
// point at the analysis database.
func New(ctx context.Context, cfg *config.Config, db *pgxpool.Pool, kc kafka.ClientConfig) (*App, error) {
	a := cfg.Analysis
	loc, err := time.LoadLocation(a.Timezone)
	if err != nil {
		return nil, err
	}
	st := store.New(db, loc)
	st.ErasureMode = cfg.Analysis.Erasure.Mode
	st.ErasureKey = cfg.Analysis.Erasure.Key()
	st.Replaced = func(kind string, n int) { ametrics.ErasureReplaced.WithLabelValues(kind).Add(float64(n)) }
	st.FBResults = cfg.Analysis.Media.FacebookResults.Publish
	st.FBResult = func(outcome string, n int) { ametrics.FBResults.WithLabelValues(outcome).Add(float64(n)) }
	st.PagesFirst = cfg.Analysis.Media.PagesFirst
	if c := cfg.Analysis.Media.ChosenComments; c.Enabled {
		st.ChosenPictures = c.Platforms
	}
	st.CommentShare = cfg.Analysis.Comments.SampleShare
	st.CommentTop = cfg.Analysis.Comments.AlwaysTop
	st.ShortHolds = cfg.Analysis.Comments.ShortHolds
	st.FullOwn = cfg.Analysis.Comments.Full.OwnPages
	st.HoldsGo = cfg.Analysis.Comments.Pieces.Drop
	depth := ingest.SharedDepth(st.QueueDepth, cfg.Analysis.Backpressure.CheckEvery)
	if cfg.Analysis.Backpressure.HoldOldTop {
		st.OldTopsWait = oldTopsWait(depth, cfg.Analysis.Backpressure)
	}
	if cfg.Analysis.Comments.OldWaiting.SetAside {
		// What leaves the list would come back to it otherwise.
		st.OldTopsWait = func(context.Context) bool { return true }
	}
	st.RankKeep, st.RankMin = cfg.Analysis.Comments.Ranks.Keep, cfg.Analysis.Comments.RankMin()
	st.ReadGoes = cfg.Analysis.Comments.ReadLeaves.Check
	st.NamesHeldDays = cfg.Analysis.Names.HeldDays
	if n := cfg.Analysis.Names; n.Apply {
		st.NamesLimit = n.DailyLimit
	}
	st.EmbedEnabled = cfg.Analysis.Embed.Enabled
	st.HistoryAfter = cfg.Analysis.History.After
	st.NewestFirst, st.OldFirst = cfg.Analysis.History.NewestFirst, cfg.Analysis.History.FirstWithin
	st.PostsFirst = cfg.Analysis.Batch.PostsFirst
	st.CompanyWait, st.TitleWait = cfg.Analysis.Batch.CommentsWait, cfg.Analysis.Batch.TitleWait
	if c := cfg.Analysis.Comments; c.SampleFirst && c.SampleShare < 1 {
		st.SampleFirst, st.TopLater = c.SampleBudgetShare, c.TopLaterBelow
	}
	if m := cfg.Analysis.MediaContext; m.Posts {
		st.PostWait = store.PostWait{For: m.Wait, Client: m.ClientWait, First: m.FirstWait, Names: m.NamesFiles, Late: m.AgainWithin, Again: m.AgainDaily > 0, NoText: m.WithoutText, Little: pipeline.LittleText}
	}
	st.KeywordOutcomes = cfg.Analysis.Keywords.Discover.Actions.Outcomes
	st.AudienceEdges = cfg.Analysis.Audience.Enabled
	st.AudienceKeepDays = cfg.Analysis.Audience.KeepDays
	tax, err := taxonomy.Load(a.TaxonomyFile)
	if err != nil {
		return nil, err
	}
	var opts []registry.Option
	if addr := cfg.Valkey.Address(); addr != "" {
		lf, err := sharedLimiters(cfg)
		if err != nil {
			return nil, err
		}
		opts = append(opts, registry.WithLimiters(lf))
	}
	providers, err := registry.New(a.Providers, opts...)
	if err != nil {
		return nil, err
	}
	calib, err := pipeline.LoadCalibrations(a.CalibrationDir)
	if err != nil {
		return nil, err
	}
	p := pipeline.New(st, providers, tax, a, calib)
	if a.Comments.OldWaiting.SetAside {
		st.OldTopStays = p.OldStays
	}
	st.Found = p.Found
	if a.Entities.PublishNamed {
		st.Named = p.Named
	}
	return &App{Cfg: cfg, DB: db, Store: st, Pipeline: p, Kafka: kc, File: tax, depth: depth}, nil
}

// Prepare migrates, seeds the registry when empty, creates the partitions
// around now and loads the registry.
func (a *App) Prepare(ctx context.Context, migrate bool) error {
	if migrate {
		if err := store.Migrate(ctx, a.DB); err != nil {
			return err
		}
	}
	seed, err := entities.LoadSeed(a.Cfg.Analysis.EntitiesSeed)
	if err != nil {
		return err
	}
	if seeded, err := a.Store.SeedIfEmpty(ctx, seed); err != nil {
		return err
	} else if seeded {
		slog.Info("analysis: entity registry seeded", "entities", len(seed.Entities))
	}
	if a.Cfg.Analysis.Topics.Dynamic {
		if seeded, err := a.Store.SeedTopicsIfEmpty(ctx, a.File); err != nil {
			return err
		} else if seeded {
			slog.Info("analysis: topic list seeded", "version", a.File.Version, "topics", a.File.Len())
		}
	}
	if err := a.Store.EnsureWindow(ctx, time.Now(), 1, 2); err != nil {
		return err
	}
	if err := a.RefreshTaxonomy(ctx); err != nil {
		return err
	}
	return a.RefreshEntities(ctx)
}

// RefreshTaxonomy loads the latest version of the dynamic topic list.
func (a *App) RefreshTaxonomy(ctx context.Context) error {
	if !a.Cfg.Analysis.Topics.Dynamic {
		return nil
	}
	tax, err := a.Store.LoadTaxonomy(ctx)
	if err != nil {
		return err
	}
	a.Pipeline.SetTaxonomy(tax)
	return nil
}

// Curator returns the topic curation job.
func (a *App) Curator() *curate.Curator {
	return &curate.Curator{Store: a.Store, Providers: a.Pipeline.Providers, Pricing: provider.Pricing(a.Cfg.Analysis.Pricing),
		Cfg: a.Cfg.Analysis.Topics, Taxonomy: a.Pipeline.Taxonomy, Allow: a.budgetAllow}
}

// budgetAllow checks the daily budget for a call that isn't urgent.
func (a *App) budgetAllow(ctx context.Context, route string, est float64) (bool, error) {
	return a.Pipeline.Budget.Allow(ctx, route, est, false)
}

// EntityCurator returns the entity registry curation job.
func (a *App) EntityCurator() *curate.EntityCurator {
	c := a.Cfg.Analysis
	return &curate.EntityCurator{Store: a.Store, Providers: a.Pipeline.Providers, Pricing: provider.Pricing(c.Pricing),
		Route: c.Topics.Curation, MinSeen: c.Entities.MinSeen, Registry: a.Pipeline.Entities, MaskPII: c.Privacy.MaskPII,
		MaskTags: c.Privacy.MaskTaggedUsers, Allow: a.budgetAllow}
}

// KeywordJob returns the keyword variants job.
func (a *App) KeywordJob() *keywords.Job {
	c := a.Cfg.Analysis
	return &keywords.Job{Store: a.Store, Providers: a.Pipeline.Providers, Pricing: provider.Pricing(c.Pricing), Cfg: c.Keywords,
		Allow: a.budgetAllow}
}

// CandidateJob returns the candidate scores job.
func (a *App) CandidateJob() *candidates.Job {
	return &candidates.Job{Store: a.Store, Entities: a.Pipeline.Entities, Cfg: a.Cfg.Analysis.Candidates,
		Everyday: a.Cfg.Analysis.Keywords.Discover.Everyday.Apply}
}

// ScoreBots scores the authors active in the window.
func (a *App) ScoreBots(ctx context.Context) (store.BotRun, error) {
	b := a.Cfg.Analysis.Bots
	t := bots.Thresholds{Suspected: b.SuspectedScore, Likely: b.LikelyScore, MinItems: b.MinItems}
	return a.Store.ScoreAuthors(ctx, b.Window, b.MinItems, b.CoordinationAuthors, func(s core.AuthorSignals) (int, string, []string) {
		return bots.Score(s, t)
	})
}

// rankPosts is how many posts one ranking pass reads from the work list;
// a tick runs passes until the list is empty or rankPasses ran.
const (
	rankPosts  = 500
	rankPasses = 20
)

// RankComments ranks the comments of the posts on the work list and
// stores the held ones now among their post's top comments, to be read
// (owner D-093).
func (a *App) RankComments(ctx context.Context) error {
	c := a.Cfg.Analysis.Comments
	// At the post cap nothing more is queued that can wait: the work list
	// keeps the posts (analysis.backpressure.hold_comments).
	if bp := a.Cfg.Analysis.Backpressure; bp.HoldComments && bp.MaxQueuePosts > 0 {
		if n, err := a.queueDepth(ctx); err != nil {
			return err
		} else if n >= bp.MaxQueuePosts {
			slog.Info("analysis: comments not ranked while the queue is at the post cap", "waiting", n)
			return nil
		}
	}
	var posts, read, raised, resent, fetch, waits int
	for range rankPasses {
		run, err := a.Store.RankComments(ctx, c.AlwaysTop, c.TopMinScore, rankPosts, a.Pipeline.Plan)
		posts, raised, resent, fetch = posts+run.Posts, raised+run.Raised, resent+run.Resent, fetch+run.Fetch
		ametrics.RanksTrimmed.WithLabelValues().Add(float64(run.Trimmed))
		for platform, n := range run.Waits {
			waits += n
			ametrics.CommentTopsWait.WithLabelValues(platform).Add(float64(n))
		}
		for platform, reasons := range run.Read {
			for reason, n := range reasons {
				read += n
				if n > 0 {
					ametrics.CommentReads.WithLabelValues(platform, reason).Add(float64(n))
				}
			}
		}
		if err != nil {
			return err
		}
		if run.Posts < rankPosts {
			break
		}
	}
	if read > 0 || raised > 0 || resent > 0 || fetch > 0 || waits > 0 {
		slog.Info("analysis: comments ranked", "posts", posts, "read", read, "sample_raised", raised, "sample_sent_again", resent, "to_fetch", fetch,
			"old_waiting_for_room", waits)
	}
	// With room, the posts whose old top comments had none are ranked again,
	// on the next tick (also those from before the setting went off).
	if wait := a.Store.OldTopsWait; wait == nil || !wait(ctx) {
		n, err := a.Store.RankLater(ctx, laterPosts)
		if err != nil {
			return err
		}
		if n > 0 {
			slog.Info("analysis: room again for old posts' top comments", "posts", n)
		}
	}
	return nil
}

// laterPosts is how many posts come back to the ranking at a time: at most 50
// comments of each, so the queue passes its limit by 100,000 at the most.
const laterPosts = 2000

// oldTopsWait is whether the queue is too full for old posts' top comments:
// from max_queue on, until it is down to resume_queue. The ranking and the
// fetching job both ask, so one at a time.
func oldTopsWait(depth func(context.Context) (int64, error), bp config.AnalysisBackpressure) func(context.Context) bool {
	var mu sync.Mutex
	gate := &ingest.Gate{Max: bp.MaxQueue, Resume: bp.ResumeQueue, Every: bp.CheckEvery, Depth: depth}
	return func(ctx context.Context) bool {
		mu.Lock()
		defer mu.Unlock()
		return gate.Full(ctx)
	}
}

// postsWaiting counts the posts waiting for analysis.
func (a *App) postsWaiting(ctx context.Context) (int64, error) {
	n, err := a.Store.PostsWaiting(ctx)
	if err == nil {
		ametrics.PostsWaiting.Set(float64(n))
	}
	return n, err
}

// trimPosts is how many posts one step of the ranking's trimming takes.
const trimPosts = 1000

// trimRanks gives the job that takes everything but each post's best comments
// out of the ranking (analysis.comments.ranks), in passes over all posts, one a
// day. The ranking itself does it for the posts whose counts change; the first
// pass has every comment counted before the setting before it. A step waits as
// long as it took, so half of the time belongs to the others. A failed pass goes
// on where it stopped; a restart begins a new one.
func (a *App) trimRanks() func(context.Context) error {
	var began time.Time
	var after string
	var gone int64
	return func(ctx context.Context) error {
		if after == "" {
			if time.Since(began) < 24*time.Hour {
				return nil
			}
			began, gone = time.Now(), 0
		}
		var since time.Time
		if days := a.Cfg.Analysis.Comments.Ranks.Days; days > 0 {
			since = began.AddDate(0, 0, -days)
		}
		for {
			step := time.Now()
			last, n, err := a.Store.TrimRanks(ctx, after, trimPosts, since)
			gone += n
			ametrics.RanksTrimmed.WithLabelValues().Add(float64(n))
			if err != nil {
				if after == "" {
					began = time.Time{}
				}
				return err
			}
			if after = last; after == "" {
				slog.Info("analysis: ranking trimmed to each post's best comments", "rows_removed", gone, "took", time.Since(began).Round(time.Second))
				return nil
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(time.Since(step)):
			}
		}
	}
}

// openArchive connects to the platform's ClickHouse with the running
// service's own login.
func openArchive(ctx context.Context) (*archive.DB, error) {
	c, err := archive.ConfigFromEnv(os.Getenv)
	if err != nil {
		return nil, err
	}
	c.Limits = archive.LiveLimits
	return archive.Open(ctx, c, "sb-analysis")
}

// openHolds and openPlaces give it as what each job asks of it: a nil
// connection with an error would not be a nil interface.
func openHolds(ctx context.Context) (holds.Archive, error) {
	db, err := openArchive(ctx)
	if err != nil {
		return nil, err
	}
	return db, nil
}

func openPlaces(ctx context.Context) (places.Archive, error) {
	db, err := openArchive(ctx)
	if err != nil {
		return nil, err
	}
	return db, nil
}

// RefreshEntities reloads the registry snapshot.
func (a *App) RefreshEntities(ctx context.Context) error {
	reg, err := a.Store.LoadRegistry(ctx)
	if err != nil {
		return err
	}
	a.Pipeline.SetEntities(reg)
	return nil
}

// Components returns the run functions of the given roles. It may wait for
// what they need, until ctx ends.
func (a *App) Components(ctx context.Context, roles []string) ([]func(context.Context) error, error) {
	var fns []func(context.Context) error
	cfg := a.Cfg.Analysis
	for _, r := range roles {
		switch r {
		case "ingest":
			bp := cfg.Backpressure
			gate := &ingest.Gate{Max: bp.MaxQueue, Resume: bp.ResumeQueue, Every: bp.CheckEvery, Depth: a.queueDepth}
			var postGate, sampleGate *ingest.Gate
			if bp.MaxQueuePosts > 0 {
				postGate = &ingest.Gate{Max: bp.MaxQueuePosts, Resume: bp.ResumeQueuePosts, Every: bp.CheckEvery, Depth: a.queueDepth}
			}
			if bp.MaxWaitingPosts > 0 {
				sampleGate = postGate
				postGate = &ingest.Gate{Max: bp.MaxWaitingPosts, Resume: bp.ResumeWaitingPosts, Every: bp.CheckEvery, Depth: a.postsWaiting}
			}
			if cfg.Dialect.Enabled {
				lctx, cancel := context.WithTimeout(ctx, time.Minute)
				d, err := loadDialect(lctx, a.Store, cfg.Dialect)
				cancel()
				if err != nil {
					return nil, err
				}
				a.Store.DialectLabel = dialectLabel(d)
			}
			dec := adapter.NewDecoder(cfg.Inputs)
			dec.Candidates = cfg.Candidates.Enabled
			dec.CommentMetrics = cfg.Comments.MetricsTopic && cfg.Comments.AlwaysTop > 0
			var lists *location.Lists
			if cfg.Location.Enabled {
				l, err := location.Default()
				if err != nil {
					return nil, err
				}
				lists = l
			}
			var past func(context.Context, []string) error
			if cfg.Past.Apply {
				past = a.Pipeline.TakePast
			}
			in := ingest.Config{Kafka: a.Kafka, Group: cfg.ConsumerGroup, Decoder: dec,
				Store: a.Store, Plan: a.Pipeline.Plan, Media: cfg.Media.Enabled, Consumer: cfg.Media.Consumer, Gate: gate, PostGate: postGate,
				HoldComments: bp.HoldComments, SampleGate: sampleGate,
				Location: lists, Past: past}
			if cfg.Comments.OldWaiting.SetAside {
				in.HoldOld = a.Pipeline.HoldsOld
			}
			readers := []ingest.Config{in}
			if cfg.Ingest.CommentsApart && len(dec.CommentTopics()) > 0 {
				// Each reader has gates of its own: they aren't shared
				// between goroutines, only their counts of the queue are.
				first, comments := in, in
				first.Part, first.Gate, first.SampleGate = ingest.PartFirst, nil, nil
				comments.Part, comments.PostGate, comments.Workers = ingest.PartComments, nil, cfg.Ingest.CommentWorkers
				if bp.HoldComments && sampleGate == nil && postGate != nil {
					comments.SampleGate = &ingest.Gate{Max: bp.MaxQueuePosts, Resume: bp.ResumeQueuePosts, Every: bp.CheckEvery, Depth: a.queueDepth}
				}
				readers = []ingest.Config{first, comments}
			}
			var before *ingest.Consumer
			for _, r := range readers {
				r.After = before
				c, err := ingest.New(r)
				if err != nil {
					return nil, err
				}
				before = c
				fns = append(fns, c.Run)
			}
			if lists != nil {
				fns = append(fns, a.accountLocations(lists)...)
			}
			if cfg.Audience.Enabled {
				fns = append(fns, a.audienceRollup)
			}
			if cfg.Audience.Mix.Enabled {
				fns = append(fns, a.audienceMix)
			}
			if cfg.Erasure.Lifecycle {
				fns = append(fns, a.personalErasures()...)
			}
			if cfg.Keywords.Discover.Actions.Enabled {
				fns = append(fns, a.keywordActions)
			}
			if cfg.Clients.Enabled {
				fns = append(fns, a.clientSources, a.clientSourcesTotals)
			}
			if cfg.Brands.Enabled {
				fns = append(fns, a.trackedBrands, a.trackedBrandsTotals)
			}
			if cfg.Names.Enabled {
				// Before the first comment is taken from Kafka.
				names, err := a.Store.NameSetState(context.Background())
				if err == nil {
					err = a.loadNames(context.Background(), names)
				}
				if err != nil {
					return nil, err
				}
				fns = append(fns, a.trackedNames, a.lookForNames, a.trackedNamesTotals)
			}
			if cfg.Names.Apply {
				if cfg.Comments.Pieces.Drop && cfg.Names.HeldDays > 0 {
					slog.Warn("analysis: tracked names are looked for only among the held comments still here (comments.pieces.drop is on)")
				}
				fns = append(fns, a.readHeldNames)
			} else if err := a.Store.ForgetNameSearch(context.Background()); err != nil {
				return nil, err
			}
			if cfg.Comments.AlwaysBrand {
				// The keywords tied to a brand, resolved again every minute
				// against the registry (owner D-093). Counts only: the
				// owner's list is never logged.
				last := -1
				fns = append(fns, func(ctx context.Context) error {
					return Every(ctx, "brand-keywords", time.Minute, func(ctx context.Context) error {
						terms, err := a.Store.CandidateKeywords(ctx)
						if err != nil {
							return err
						}
						if n := a.Pipeline.SetBrandKeywords(terms); n != last {
							slog.Info("analysis: keywords tied to a brand", "keywords", n)
							last = n
						}
						return nil
					})
				})
			}
			if cfg.Comments.Full.Enabled {
				if cfg.Comments.Pieces.Drop && !cfg.Comments.Full.Fetch {
					slog.Warn("analysis: the set read in full finds only the held comments still here (comments.pieces.drop is on, comments.full.fetch off)")
				}
				job := a.fullRead()
				fns = append(fns, func(ctx context.Context) error {
					return Every(ctx, "comments-read-in-full", time.Minute, job)
				})
			} else if err := a.Store.ForgetFull(context.Background()); err != nil {
				return nil, err
			}
			if cfg.Comments.AlwaysTop > 0 {
				// Ranking takes row locks (SKIP LOCKED): replicas share it.
				fns = append(fns, func(ctx context.Context) error {
					return Every(ctx, "comment-ranks", cfg.Comments.RankEvery, a.RankComments)
				})
			}
			if cfg.Candidates.Enabled {
				// Scoring takes row locks (SKIP LOCKED): replicas share it.
				job := a.CandidateJob()
				fns = append(fns, func(ctx context.Context) error {
					return Every(ctx, "candidate-scores", cfg.Candidates.Every, func(ctx context.Context) error {
						run, err := job.Run(ctx)
						if run.Published > 0 || run.Undecodable > 0 {
							slog.Info("analysis: candidate scores", "scored", run.Scored, "published", run.Published,
								"unchanged", run.Unchanged, "undecodable", run.Undecodable)
						}
						return err
					})
				})
			}
		case "pipeline":
			if err := a.Pipeline.RecordModels(context.Background()); err != nil {
				return nil, err
			}
			fns = append(fns, a.Pipeline.RunRealtime, a.Pipeline.RunBatch,
				func(ctx context.Context) error {
					// Once a minute: the alerts on these wait 10 minutes or
					// more, and the database is shared.
					return Every(ctx, "queue-metrics", time.Minute, a.Pipeline.QueueMetrics)
				})
		case "media":
			if !cfg.Media.Enabled {
				continue
			}
			objs := a.Objects
			if objs == nil {
				if a.S3 == nil {
					return nil, errors.New("media role needs S3")
				}
				objs = media.MinioObjects{Client: a.S3}
			}
			w := &media.Worker{P: a.Pipeline, Objects: objs, Cfg: cfg.Media}
			if cfg.Faces.Enabled {
				// Faces (REQ-028): set up before the worker starts, so
				// nothing changes under it.
				if crops := a.faceCrops(ctx, cfg.Faces, len(roles) == 1); crops != nil {
					w.Faces, w.Crops = faces.New(cfg.Faces), crops
					fns = append(fns, func(ctx context.Context) error {
						// Crops an erasure (apply mode) queued.
						return Every(ctx, "face-crop-deletes", time.Minute, func(ctx context.Context) error {
							n, err := media.DeleteCrops(ctx, a.Store, crops, 500)
							if n > 0 {
								slog.Info("analysis: face crops deleted after an erasure", "crops", n)
							}
							return err
						})
					})
					fns = append(fns, a.faceMatching(cfg.Faces.Match)...)
					if cfg.Faces.Actions.Enabled {
						fns = append(fns, a.faceActions)
					}
				}
			}
			fns = append(fns, w.Run, func(ctx context.Context) error {
				return Every(ctx, "media-ttl", time.Minute, func(ctx context.Context) error {
					risk, err := a.Store.TTLAtRisk(ctx, 6*time.Hour)
					if err != nil {
						return err
					}
					ametrics.MediaAtRisk.Set(float64(risk.All))
					ametrics.MediaAtRiskNew.Set(float64(risk.New))
					ametrics.MediaAtRiskOwn.Set(float64(risk.Accounts))
					// The backlog by type: a growing video backlog means
					// speech-to-text (or ffmpeg) can't keep up.
					pending, err := a.Store.PendingMedia(ctx)
					if err != nil {
						return err
					}
					byType := map[string]float64{"image": 0, "video": 0}
					for kind, n := range pending {
						t := "image"
						if (&core.MediaJob{Kind: kind}).IsVideo() {
							t = "video"
						}
						byType[t] += float64(n)
					}
					for t, n := range byType {
						ametrics.MediaPending.WithLabelValues(t).Set(n)
					}
					return nil
				})
			})
		case "embed":
			if !cfg.Embed.Enabled {
				continue
			}
			ec := cfg.Embed
			w := &embed.Worker{Store: a.Store, Cfg: ec, Embedder: &embed.Client{URL: ec.URL, HTTP: &http.Client{Timeout: ec.Timeout}}}
			if ec.Provider != "" {
				// An outside provider (D-094): its key and endpoint from
				// analysis.providers, text as it may leave the service,
				// and the embeddings' own budget line.
				pc := cfg.Providers[ec.Provider]
				w.Embedder = &embed.OpenAI{BaseURL: pc.BaseURL, APIKey: pc.APIKey, Model: ec.Model, Dims: ec.Dims,
					HTTP: &http.Client{Timeout: ec.Timeout}}
				w.Outbound = func(text string, tags []textnorm.Span) string { return a.Pipeline.Outbound(text, tags, 0) }
				w.Allow, w.Pricing = a.budgetAllow, provider.Pricing(cfg.Pricing)
			}
			fns = append(fns, func(ctx context.Context) error {
				// An outside provider without its key: nothing is sent; the
				// role says so and stays idle, and the pod's other roles go
				// on (the key comes as an environment variable, so a
				// restart picks it up).
				if ec.Provider != "" && cfg.Providers[ec.Provider].APIKey == "" {
					slog.Error("analysis: embeddings off, the provider has no key; the embed role waits for a restart",
						"provider", ec.Provider, "env", "SB_ANALYSIS_ANALYSIS__PROVIDERS__"+strings.ToUpper(ec.Provider)+"__API_KEY")
					<-ctx.Done()
					return nil
				}
				// The vectors' table needs pgvector, and must not hold
				// another model's vectors: until then the role waits,
				// saying so, and the pod's other roles go on.
				for {
					err := a.Store.EnsureEmbeddings(ctx, ec.Dims, ec.Model)
					if err == nil {
						break
					}
					slog.Error("analysis: embeddings not set up; the embed role waits", "err", err)
					select {
					case <-ctx.Done():
						return nil
					case <-time.After(10 * time.Minute):
					}
				}
				return w.Run(ctx)
			}, func(ctx context.Context) error {
				return Every(ctx, "embed-queue", time.Minute, func(ctx context.Context) error {
					fresh, old, err := a.Store.EmbedQueue(ctx)
					if err != nil {
						return err
					}
					if ec.SkipOld {
						ametrics.EmbedPending.Set(float64(fresh))
					} else {
						ametrics.EmbedPending.Set(float64(fresh + old))
					}
					ametrics.EmbedOld.Set(float64(old))
					return nil
				})
			})
		case "relay":
			p, err := a.producer()
			if err != nil {
				return nil, err
			}
			rl := &relay.Relay{Store: a.Store, Producer: p}
			fns = append(fns, rl.Run)
		case "vectors":
			if !cfg.Vectors.Enabled {
				continue
			}
			fn, err := a.vectorsRole()
			if err != nil {
				return nil, err
			}
			fns = append(fns, fn)
		case "rollup":
			// The scheduled jobs: rollups, topic curation, keyword
			// variants, bot scoring (each takes a database lock or a
			// lease, so replicas do not overlap),
			// and the page backfill of queued short posts (migration
			// 00011), until it is done; with history.newest_first also the
			// one that gives old entries their place in line (00067).
			if cfg.History.NewestFirst {
				fns = append(fns, func(ctx context.Context) error {
					return a.Store.RunBackfillOldOrder(ctx, store.BackfillRows, store.BackfillPause)
				})
			}
			fns = append(fns, func(ctx context.Context) error {
				return a.Store.RunBackfillPages(ctx, store.BackfillRows, store.BackfillPause)
			}, func(ctx context.Context) error {
				return Every(ctx, "rollups", cfg.Rollups.Every, func(ctx context.Context) error {
					n, err := a.Store.RecomputeDirtyDays(ctx, 50, 30*time.Second)
					ametrics.RollupDays.WithLabelValues().Add(float64(n))
					return err
				})
			})
			if cfg.Comments.Pieces.Enabled {
				fns = append(fns, func(ctx context.Context) error {
					return Every(ctx, "comment-pieces", 10*time.Minute, func(ctx context.Context) error {
						n, err := a.Store.HoldPieces(ctx, time.Now())
						if n > 0 {
							slog.Info("analysis: pieces made for the comments held unread", "pieces", n)
						}
						return err
					})
				})
			}
			if cfg.Comments.Ranks.Keep > 0 {
				trim := a.trimRanks()
				fns = append(fns, func(ctx context.Context) error {
					return Every(ctx, "comment-ranks-trim", 10*time.Minute, trim)
				})
			}
			if p := cfg.Comments.Pieces; p.Check {
				job := &holds.Job{Store: a.Store, Open: openHolds, Keep: p.Keep, Drop: p.Drop, DropOld: p.OldList.Drop, DropRead: cfg.Comments.ReadLeaves.Drop,
					Rows: p.RowsPerHour, Plan: a.Pipeline.Plan, Counted: cfg.Keywords.File != "" && cfg.Keywords.Discover.Enabled, Now: time.Now}
				fns = append(fns, func(ctx context.Context) error {
					return Every(ctx, "comment-pieces-check", 10*time.Minute, job.Check)
				})
				if p.Drop {
					fns = append(fns, func(ctx context.Context) error {
						return Every(ctx, "comment-fetches", 15*time.Minute, job.Fetch)
					})
				}
				if rb := cfg.Comments.ReadBack; rb.Since != "" {
					since, err := rb.Day()
					if err != nil {
						return nil, fmt.Errorf("analysis.comments.read_back.since: %w", err)
					}
					job.BackSince, job.BackBelow = since, rb.Below
					fns = append(fns, func(ctx context.Context) error {
						return Every(ctx, "comments-read-back", time.Minute, job.Back)
					})
				}
				if f := cfg.Comments.Full; f.Fetch {
					job.SetDays = f.Days
					job.SetPays = func(ctx context.Context) (bool, error) { return a.Pipeline.Budget.LinePays(ctx, store.LineFull) }
					fns = append(fns, func(ctx context.Context) error {
						return Every(ctx, "full-read-fetch", time.Minute, job.Set)
					})
				}
				if o := cfg.Comments.OldWaiting; o.Check {
					job.SetAside, job.Pause, job.RestFrom, job.RestUntil, job.Kept = o.SetAside, o.Pause, o.RestFrom, o.RestUntil, a.keptWaiting
					fns = append(fns, func(ctx context.Context) error {
						return Every(ctx, "comments-old-waiting", time.Minute, job.Waiting)
					})
				}
				if p.OldList.Check {
					fns = append(fns, func(ctx context.Context) error {
						return Every(ctx, "comments-old-list", time.Minute, job.Old)
					})
				}
				if cfg.Comments.ReadLeaves.Check {
					fns = append(fns, func(ctx context.Context) error {
						return Every(ctx, "comments-read-check", time.Minute, job.Leave)
					})
				}
			}
			if l := cfg.Location; l.Enabled && l.Reread > 0 {
				lists, err := location.Default()
				if err != nil {
					return nil, err
				}
				job := &places.Reread{Store: a.Store, Lists: lists, Open: openPlaces, Run: l.Reread, Rows: places.RowsPerHour, Now: time.Now}
				fns = append(fns, func(ctx context.Context) error {
					return Every(ctx, "location-reread", time.Minute, job.Do)
				})
			}
			if cfg.Past.Enabled {
				fns = append(fns, func(ctx context.Context) error {
					return Every(ctx, "past-readings", cfg.Past.SweepEvery, a.Pipeline.SweepPast)
				})
			}
			if fb := cfg.Media.FacebookResults; fb.Publish {
				fns = append(fns, func(ctx context.Context) error {
					return Every(ctx, "facebook-results", time.Minute, a.facebookResults(fb, cfg.Faces.Enabled))
				})
			}
			if cfg.Topics.Dynamic {
				cur := a.Curator()
				fns = append(fns, func(ctx context.Context) error {
					return Every(ctx, "topic-curation", cfg.Topics.CurateEvery, func(ctx context.Context) error {
						_, err := cur.Run(ctx)
						return err
					})
				}, func(ctx context.Context) error {
					return Every(ctx, "topic-rest", 24*time.Hour, cur.Rest)
				})
			}
			if cfg.Entities.Auto {
				ec := a.EntityCurator()
				fns = append(fns, func(ctx context.Context) error {
					return Every(ctx, "entity-curation", cfg.Entities.CurateEvery, func(ctx context.Context) error {
						_, err := ec.Run(ctx)
						return err
					})
				})
			}
			fns = append(fns, func(ctx context.Context) error {
				return Every(ctx, "candidates-waiting", 10*time.Minute, a.candidatesWaiting)
			})
			if cfg.Keywords.File != "" {
				kj := a.KeywordJob()
				fns = append(fns, func(ctx context.Context) error {
					return Every(ctx, "keyword-variants", cfg.Keywords.Every, func(ctx context.Context) error {
						st, err := kj.Run(ctx)
						if st.Requests > 0 {
							slog.Info("analysis: keyword variants", "expanded", st.Expanded, "failed", st.Failed, "requests", st.Requests)
						}
						return err
					})
				})
			}
			if cfg.Keywords.File != "" && cfg.Keywords.Discover.Enabled {
				// The keyword list that grows (REQ-027): each day counted
				// once (a database lock), then its candidates; every pass
				// the model checks the terms due (keywords route and its
				// budget line), and the lifecycle applies caps, expiry,
				// pins and blocks.
				dj := &discover.Job{Store: a.Store, Cfg: cfg.Keywords.Discover, Entities: a.Pipeline.Entities,
					Providers: a.Pipeline.Providers, Pricing: provider.Pricing(cfg.Pricing), Route: cfg.Keywords.Route, Allow: a.budgetAllow}
				fns = append(fns, func(ctx context.Context) error {
					return Every(ctx, "keyword-discovery", cfg.Keywords.Discover.Every, func(ctx context.Context) error {
						run, err := dj.Run(ctx)
						// Counts only: neither the groups nor the terms are logged.
						if run.Days > 0 || run.Requests > 0 || run.Settled.Changed > 0 || run.Settled.Published > 0 || run.Settled.Withdrawn > 0 ||
							run.Settled.Overrides > 0 || run.Settled.Everyday > 0 || run.Variants > 0 {
							slog.Info("analysis: keyword discovery", "days", run.Days, "items", run.Items, "matched", run.Matched,
								"candidates_added", run.Added, "candidates_refreshed", run.Refreshed, "requests", run.Requests,
								"accepted", run.Accepted, "rejected", run.Rejected, "skipped", run.Skipped, "failed", run.Failed,
								"deferred", run.Deferred, "activated", run.Settled.Activated, "deactivated", run.Settled.Deactivated,
								"expired", run.Settled.Expired, "blocked", run.Settled.Blocked, "published", run.Settled.Published,
								"withdrawn", run.Settled.Withdrawn, "overrides", run.Settled.Overrides,
								"overrides_waiting", run.Settled.OverridesWaiting, "everyday_changed", run.Settled.Everyday,
								"everyday_variants_changed", run.Variants, "waiting_comparison", run.Settled.Waiting)
						}
						return err
					})
				})
			}
			if cfg.Bots.Enabled {
				fns = append(fns, func(ctx context.Context) error {
					return Every(ctx, "bot-scoring", cfg.Bots.Every, func(ctx context.Context) error {
						run, err := a.ScoreBots(ctx)
						if err == nil {
							slog.Info("analysis: authors scored", "scored", run.Scored, "flagged", run.Flagged, "changed", run.Changed)
						}
						return err
					})
				})
			}
		default:
			return nil, fmt.Errorf("unknown role %q (want %s)", r, strings.Join(Roles, ", "))
		}
	}
	// Every role reads the registry and the topic list: refresh them.
	fns = append(fns, func(ctx context.Context) error {
		return Every(ctx, "entities", time.Minute, func(ctx context.Context) error {
			return errors.Join(a.RefreshTaxonomy(ctx), a.RefreshEntities(ctx))
		})
	})
	return fns, nil
}

// candidatesWaiting shows how many names and topics wait for the curation, and
// how long the topic list is.
func (a *App) candidatesWaiting(ctx context.Context) error {
	c := a.Cfg.Analysis
	names, topics, err := a.Store.WaitingCandidates(ctx, c.Entities.MinSeen, c.Topics.ApproveMinItems)
	if err != nil {
		return err
	}
	ametrics.CandidatesWaiting.WithLabelValues("entities").Set(float64(names))
	ametrics.CandidatesWaiting.WithLabelValues("topics").Set(float64(topics))
	listed, resting, err := a.Store.TopicsListed(ctx)
	if err != nil {
		return err
	}
	ametrics.Topics.WithLabelValues("listed").Set(float64(listed))
	ametrics.Topics.WithLabelValues("resting").Set(float64(resting))
	return nil
}

// facebookResults sends out a batch of the stored results of fbs's own files
// (with publish_stored), queues their faces found before for the face publish
// job, and shows how many of both wait.
func (a *App) facebookResults(cfg config.FacebookResultsConfig, faces bool) func(context.Context) error {
	return func(ctx context.Context) error {
		if cfg.PublishStored {
			if _, err := a.Store.PublishStoredFB(ctx, cfg.StoredBatch); err != nil {
				return err
			}
		}
		waiting, err := a.Store.StoredFBWaiting(ctx)
		if err != nil {
			return err
		}
		ametrics.FBWaiting.Reset()
		for kind, n := range waiting {
			ametrics.FBWaiting.WithLabelValues(kind).Set(float64(n))
		}
		if !faces {
			return nil
		}
		if cfg.PublishStored {
			if _, err := a.Store.QueueStoredFBFaces(ctx, cfg.StoredBatch); err != nil {
				return err
			}
		}
		n, err := a.Store.StoredFBFacesWaiting(ctx)
		if err != nil {
			return err
		}
		ametrics.FBWaiting.WithLabelValues("faces").Set(float64(n))
		return nil
	}
}

// Every runs fn now and then every interval (a minute when unset).
func Every(ctx context.Context, name string, interval time.Duration, fn func(context.Context) error) error {
	if interval <= 0 {
		interval = time.Minute
	}
	return run.Every(ctx, name, interval, fn)
}

// sharedLimiters shares each provider's rps across every process using the
// same Valkey. The client connects lazily: an unreachable Valkey never stops
// the service, each process then limits itself to its share
// (analysis.rate_limit.fallback_divisor), and counts it
// (sb_analysis_rate_limit_fallback_total).
func sharedLimiters(cfg *config.Config) (registry.LimiterFunc, error) {
	tc, err := cfg.Valkey.TLS.Config()
	if err != nil {
		return nil, fmt.Errorf("valkey: %w", err)
	}
	client := redis.NewClient(&redis.Options{Addr: cfg.Valkey.Address(), Password: cfg.Valkey.Password, DB: cfg.Valkey.DB,
		TLSConfig: tc, DialTimeout: 2 * time.Second, ReadTimeout: time.Second, WriteTimeout: time.Second})
	rl := cfg.Analysis.RateLimit
	return func(name string, rps float64) registry.Limiter {
		l := ratelimit.NewShared(client, rl.KeyPrefix+name, rps, max(1, int(rps)), rl.FallbackDivisor)
		l.OnFallback = func(error) { ametrics.RateFallback.WithLabelValues(name).Inc() }
		return l
	}, nil
}

// faceCrops sets faces up for the media role (REQ-028): the crops' bucket
// (analysis.faces.bucket) and analysis.faces in Postgres. Without either it
// says why and returns nil: the media worker runs without faces, and the
// pod's other roles go on (a restart tries again). A pod of its own (alone)
// waits for a storage that doesn't answer yet: it has nothing to do without
// it, and would read every file without its faces until its next restart.
func (a *App) faceCrops(ctx context.Context, fc config.AnalysisFaces, alone bool) media.Crops {
	crops := a.Crops
	if crops == nil {
		if fc.Bucket == "" {
			slog.Error("analysis: faces off, no bucket for the crops (S3_BUCKET_FACES in platform-credentials)",
				"env", "SB_ANALYSIS_ANALYSIS__FACES__BUCKET")
			return nil
		}
		if a.S3 == nil {
			slog.Error("analysis: faces off, no S3 client")
			return nil
		}
		ok, err := a.bucketThere(ctx, fc.Bucket, alone)
		if err != nil || !ok {
			slog.Error("analysis: faces off, the crops' bucket isn't there or can't be read", "bucket", fc.Bucket, "err", err)
			return nil
		}
		crops = media.MinioCrops{Client: a.S3, Bucket: fc.Bucket}
	}
	if err := a.Store.EnsureFaces(ctx); err != nil {
		slog.Error("analysis: faces off, analysis.faces not set up", "err", err)
		return nil
	}
	slog.Info("analysis: faces on", "url", fc.URL, "bucket", fc.Bucket)
	return crops
}

// bucketThere asks for a bucket; with wait, until the storage answers.
func (a *App) bucketThere(ctx context.Context, bucket string, wait bool) (bool, error) {
	for {
		bctx, cancel := context.WithTimeout(ctx, time.Minute)
		ok, err := a.S3.BucketExists(bctx, bucket)
		cancel()
		if !wait || ctx.Err() != nil || !s3x.Unanswered(err) {
			return ok, err
		}
		slog.Warn("analysis: the object storage doesn't answer; the media worker starts once it does", "err", err)
		select {
		case <-ctx.Done():
		case <-time.After(bucketAgain):
		}
	}
}

// bucketAgain is how long after a storage that didn't answer it is asked again.
var bucketAgain = 10 * time.Second

// faceMatchParams takes the matcher's settings from analysis.faces.match.
func faceMatchParams(m config.FaceMatch) store.FaceMatchParams {
	return store.FaceMatchParams{Link: float32(m.Link), Possible: float32(m.Possible), Join: float32(m.Join), JoinOne: float32(m.JoinOne),
		JoinMean: float32(m.JoinMean), JoinRise: float32(m.JoinRise),
		Merge: float32(m.Merge), AutoLink: m.AutoLink, Neighbours: m.Neighbours, SingleDays: m.SingleDays, Round: m.Regroup}
}

// faceMatching runs the faces' matcher (their known person and unknown
// group, REQ-028 F3) and the proposals job, in the media role with faces
// on. Each runs on one pod at a time (advisory locks).
func (a *App) faceMatching(m config.FaceMatch) []func(context.Context) error {
	p := faceMatchParams(m)
	proposals := func(ctx context.Context) error {
		st, err := a.Store.ProposeFaces(ctx, p)
		ametrics.FaceProposals.WithLabelValues("merge").Add(float64(st.Merge))
		ametrics.FaceProposals.WithLabelValues("possible_match").Add(float64(st.Possible))
		if st.Groups > 0 {
			slog.Info("analysis: face groups looked at for proposals", "groups", st.Groups, "merge", st.Merge,
				"possible", st.Possible, "left_index", st.Unsearchable)
		}
		return err
	}
	again := &faceRegroup{store: a.Store, p: p, m: m, back: m.RegroupBack > 0}
	again.pending.Store(m.RegroupBack > 0 || m.Regroup > 0)
	clean := &faceClean{store: a.Store, p: p, m: m, check: m.CleanCheck, back: m.CleanBack > 0}
	clean.pending.Store(m.CleanCheck || m.CleanBack > 0 || m.Clean > 0)
	match := func(ctx context.Context) error {
		return Every(ctx, "face-match", m.Every, func(ctx context.Context) error {
			// Round after round while a whole batch was waiting.
			waiting := func() error {
				for ctx.Err() == nil {
					st, err := a.Store.MatchFaces(ctx, p, m.Batch)
					if err != nil {
						return err
					}
					countFaceMatches(st)
					if st.Faces < m.Batch {
						break
					}
				}
				return nil
			}
			if err := waiting(); err != nil {
				return err
			}
			if again.pending.Load() || clean.pending.Load() {
				// The named people's groups after the others: what leaves
				// them finds the groups as they are from then on.
				step := again.step
				if !again.pending.Load() {
					step = clean.step
				}
				if err := step(ctx); err != nil {
					return err
				}
				if !again.pending.Load() && !clean.pending.Load() {
					// Suggestions for the groups as they are now.
					return proposals(ctx)
				}
				if err := waiting(); err != nil {
					return err
				}
			}
			n, err := a.Store.UnmatchedFaces(ctx)
			if err == nil {
				ametrics.FacesUnmatched.Set(float64(n))
			}
			return err
		})
	}
	propose := func(ctx context.Context) error {
		return Every(ctx, "face-proposals", m.ProposeEvery, func(ctx context.Context) error {
			if again.pending.Load() || clean.pending.Load() {
				return nil // the groups are being taken apart; the matcher's loop looks once they're done
			}
			return proposals(ctx)
		})
	}
	// Somebody just named or confirmed is looked for among the groups held
	// already, within seconds.
	persons := func(ctx context.Context) error {
		return Every(ctx, "face-persons", m.Every, func(ctx context.Context) error {
			if clean.pending.Load() {
				return nil // their standing faces are being chosen again
			}
			n, err := a.Store.ProposePersons(ctx, p)
			if n > 0 {
				ametrics.FaceProposals.WithLabelValues("possible_match").Add(float64(n))
				slog.Info("analysis: known people looked for among the groups held", "possible", n)
			}
			return err
		})
	}
	// The persons, groups and proposals changed meanwhile go out
	// (analysis.persons.v1, analysis.face_groups.v1,
	// analysis.face_proposals.v1; F4), at the matcher's pace.
	publish := func(ctx context.Context) error {
		return Every(ctx, "face-publish", m.Every, func(ctx context.Context) error {
			for ctx.Err() == nil {
				st, err := a.Store.PublishFaces(ctx, facePublishBatch)
				if err != nil {
					return err
				}
				for topic, n := range st.Records {
					ametrics.FacesPublished.WithLabelValues(topic).Add(float64(n))
				}
				ametrics.FacesPublished.WithLabelValues("tombstone").Add(float64(st.Tombstones))
				ametrics.FacesPublished.WithLabelValues("tombstone_again").Add(float64(st.Repeated))
				if st.Read < facePublishBatch {
					break
				}
			}
			n, err := a.Store.FacePublishBacklog(ctx)
			if err == nil {
				ametrics.FacePublishQueue.Set(float64(n))
			}
			return err
		})
	}
	return []func(context.Context) error{match, propose, persons, publish}
}

// facePublishBatch is how many queued changes one round of the face
// publish job reads.
const facePublishBatch = 1000

// faceRegroup groups the stored faces again (analysis.faces.match.regroup),
// or puts a round back (regroup_back), a step at a time between two rounds
// of the matcher. The database knows how far a round is, so a restart or
// another pod goes on with it.
type faceRegroup struct {
	store   *store.Store
	p       store.FaceMatchParams
	m       config.FaceMatch
	back    bool        // a round still to put back, before a new one starts
	pending atomic.Bool // something is left to do, as far as this pod knows
}

func (r *faceRegroup) step(ctx context.Context) error {
	var st store.FaceRegroupStats
	var err error
	round, what := r.m.Regroup, "released"
	switch {
	case r.back:
		round, what = r.m.RegroupBack, "back"
		st, err = r.store.PutFacesBack(ctx, round, r.m.RegroupBatch)
	case r.m.Regroup > r.m.RegroupBack:
		st, err = r.store.RegroupFaces(ctx, r.p, round, r.m.RegroupBatch)
	default:
		st.Done = true // the round asked for is the one put back
	}
	if err != nil || st.Busy {
		return err
	}
	ametrics.FacesRegrouped.WithLabelValues(what).Add(float64(st.Faces))
	ametrics.FacesRegrouped.WithLabelValues("kept").Add(float64(st.Kept))
	ametrics.FacesRegroupLeft.Set(float64(st.Left))
	if !st.Done {
		slog.Info("analysis: faces grouped again", "round", round, "what", what, "groups", st.Groups, "faces", st.Faces,
			"kept", st.Kept, "suggestions_closed", st.Suggestions, "faces_left", st.Left)
		return nil
	}
	slog.Info("analysis: faces grouped again: nothing left to do", "round", round, "what", what)
	if r.back && r.m.Regroup > r.m.RegroupBack {
		r.back = false
		return nil // the next round follows
	}
	r.pending.Store(false)
	return nil
}

// faceClean takes the strangers out of the groups linked to a named person
// (analysis.faces.match.clean), a person a step between two rounds of the
// matcher, puts a round back (clean_back), or only counts what it would do
// (clean_check). Its log lines name nobody: a person is their place in the
// order of the numbers.
type faceClean struct {
	store       *store.Store
	p           store.FaceMatchParams
	m           config.FaceMatch
	check, back bool        // still to do, before a round starts
	pending     atomic.Bool // something is left to do, as far as this pod knows
}

func (c *faceClean) step(ctx context.Context) error {
	if c.check {
		people, err := c.store.CheckCleanFaces(ctx, c.p)
		if err != nil {
			return err
		}
		for _, n := range people {
			slog.Info("analysis: a named person's faces, checked only", facesCleaned(n)...)
		}
		slog.Info("analysis: named people's faces checked, nothing changed", "people", len(people))
		c.check = false
	}
	var st store.FaceCleanStats
	var err error
	round := c.m.Clean
	switch {
	case c.back:
		round = c.m.CleanBack
		st, err = c.store.PutCleanedBack(ctx, round)
	case c.m.Clean > c.m.CleanBack:
		st, err = c.store.CleanFaces(ctx, c.p, round)
	default:
		st.Done = true // the round asked for is the one put back, or none is
	}
	if err != nil || st.Busy {
		return err
	}
	if n := st.Person; n != nil {
		for what, faces := range map[string]int{"middle": n.Middle, "near": n.Near, "decided": n.Decided, "left": n.Leave,
			"alone": n.FacesAlone, "unsuggested": st.Unsuggested} {
			ametrics.FacesCleaned.WithLabelValues(what).Add(float64(faces))
		}
		slog.Info("analysis: a named person's faces cleaned up", append([]any{"round", round, "unsuggested", st.Unsuggested}, facesCleaned(*n)...)...)
	}
	if st.Back+st.Kept+st.Reopened > 0 {
		ametrics.FacesCleaned.WithLabelValues("back").Add(float64(st.Back))
		ametrics.FacesCleaned.WithLabelValues("kept").Add(float64(st.Kept))
		slog.Info("analysis: a clean-up of a named person's faces put back", "round", round, "faces", st.Back, "kept", st.Kept,
			"suggestions_reopened", st.Reopened)
	}
	if !st.Done {
		return nil
	}
	if c.back {
		slog.Info("analysis: named people's faces: the clean-up is put back", "round", round)
		if c.back = false; c.m.Clean > c.m.CleanBack {
			return nil // the next round follows
		}
	} else if c.m.Clean > c.m.CleanBack {
		slog.Info("analysis: named people's faces cleaned up: nothing left to do", "round", round)
	}
	c.pending.Store(false)
	return nil
}

// facesCleaned is a clean-up's counts for the log.
func facesCleaned(n store.FaceCleanPerson) []any {
	return []any{"person", n.No, "of", n.Of, "groups", n.Groups, "faces", n.Faces,
		"cover_in_middle", n.CoverIn, "cover_near_it", n.CoverNear, "cover_outside", n.CoverOut, "no_middle", n.NoMiddle, "left_alone", n.FacesAlone,
		"stay", n.Stay(), "in_middle", n.Middle, "near_it", n.Near, "decided_one_by_one", n.Decided,
		"leave", n.Leave, "of_them_same_picture", n.SamePicture, "leaving_alike", n.AlikeText(),
		"standing", n.Standing, "standing_gone", n.StandingGone, "suggestions", n.Suggestions, "suggestions_closing", n.Closing}
}

// countFaceMatches adds a matcher round to the metrics.
func countFaceMatches(st store.FaceMatchStats) {
	for k, n := range st.Outcomes {
		ametrics.FacesMatched.WithLabelValues(k[0], k[1]).Add(float64(n))
	}
	ametrics.FacesSamePicture.WithLabelValues().Add(float64(st.SamePicture))
	ametrics.FaceProposals.WithLabelValues("merge").Add(float64(st.MergeProposals))
	ametrics.FaceProposals.WithLabelValues("possible_match").Add(float64(st.Possible))
}

// accountLocations reads the accounts' own records (content.account.v1)
// in their own consumer group, decides where waiting accounts are from and
// publishes the changed locations on analysis.account_location.v1 (owner
// D-101), in the ingest role with analysis.location on. Deciding takes row
// locks (SKIP LOCKED), so replicas share it; publishing runs on one pod at
// a time (an advisory lock). Logs carry counts only.
func (a *App) accountLocations(lists *location.Lists) []func(context.Context) error {
	lc := a.Cfg.Analysis.Location
	records := func(ctx context.Context) error {
		c, err := ingest.NewLocationRecords(ingest.LocationRecordsConfig{Kafka: a.Kafka, Group: lc.ConsumerGroup,
			Lists: lists, Store: a.Store})
		if err != nil {
			return err
		}
		return c.Run(ctx)
	}
	decide := func(ctx context.Context) error {
		return Every(ctx, "location-decide", lc.Every, func(ctx context.Context) error {
			var sum store.LocationDecideStats
			for ctx.Err() == nil {
				st, err := a.Store.DecideLocations(ctx, lc.Batch)
				if err != nil {
					return err
				}
				sum.Decided += st.Decided
				sum.Known += st.Known
				sum.Changed += st.Changed
				if st.Decided < lc.Batch {
					break
				}
			}
			ametrics.LocationDecided.WithLabelValues("known").Add(float64(sum.Known))
			ametrics.LocationDecided.WithLabelValues("unknown").Add(float64(sum.Decided - sum.Known))
			ametrics.LocationDecided.WithLabelValues("changed").Add(float64(sum.Changed))
			if sum.Changed > 0 {
				slog.Info("analysis: account locations decided", "decided", sum.Decided, "known", sum.Known, "changed", sum.Changed)
			}
			n, err := a.Store.LocationDecideBacklog(ctx)
			if err == nil {
				ametrics.LocationPending.Set(float64(n))
			}
			return err
		})
	}
	public := lc.Publish == config.LocationPublishPublic
	publish := func(ctx context.Context) error {
		return Every(ctx, "location-publish", lc.Every, func(ctx context.Context) error {
			var sum store.LocationPublishStats
			for ctx.Err() == nil {
				st, err := a.Store.PublishLocations(ctx, lc.Batch, public)
				if err != nil {
					return err
				}
				sum.Records += st.Records
				sum.Tombstones += st.Tombstones
				sum.Unchanged += st.Unchanged
				if st.Read < lc.Batch {
					break
				}
			}
			ametrics.LocationPublished.WithLabelValues("record").Add(float64(sum.Records))
			ametrics.LocationPublished.WithLabelValues("tombstone").Add(float64(sum.Tombstones))
			ametrics.LocationPublished.WithLabelValues("unchanged").Add(float64(sum.Unchanged))
			if sum.Records > 0 || sum.Tombstones > 0 {
				slog.Info("analysis: account locations published", "records", sum.Records, "tombstones", sum.Tombstones,
					"unchanged", sum.Unchanged)
			}
			n, err := a.Store.LocationPublishBacklog(ctx)
			if err == nil {
				ametrics.LocationQueue.Set(float64(n))
			}
			return err
		})
	}
	return []func(context.Context) error{records, decide, publish}
}

// audienceRollup rolls the comment network's rows older than
// analysis.audience.keep_days into the monthly totals, and measures the
// network's size (D-101 L5a; the master asked to watch it, 21 Dec).
func (a *App) audienceRollup(ctx context.Context) error {
	ac := a.Cfg.Analysis.Audience
	return Every(ctx, "audience-rollup", ac.Every, func(ctx context.Context) error {
		moved := 0
		for ctx.Err() == nil {
			n, err := a.Store.RollupAudience(ctx, ac.KeepDays, ac.Batch)
			if err != nil {
				return err
			}
			moved += n
			ametrics.AudienceRolled.WithLabelValues().Add(float64(n))
			if n < ac.Batch {
				break
			}
		}
		if moved > 0 {
			slog.Info("analysis: comment network rows rolled into monthly totals", "rows", moved)
		}
		z, err := a.Store.AudienceSizes(ctx)
		if err != nil {
			return err
		}
		ametrics.AudienceRows.WithLabelValues("comments").Set(float64(z.CommentRows))
		ametrics.AudienceRows.WithLabelValues("monthly").Set(float64(z.MonthlyRows))
		ametrics.AudienceRows.WithLabelValues("accounts").Set(float64(z.Accounts))
		ametrics.AudienceBytes.Set(float64(z.Bytes))
		return nil
	})
}

// audienceMix works out, after each Iraq day, who comments on each
// account's posts, by country and language, and publishes the changed
// mixes on analysis.audience_mix.v1 (D-101 L5b).
func (a *App) audienceMix(ctx context.Context) error {
	mc := a.Cfg.Analysis.Audience.Mix
	return Every(ctx, "audience-mix", mc.Every, func(ctx context.Context) error {
		due, err := a.Store.AudienceMixDue(ctx, time.Now(), mc.After)
		if err != nil || !due {
			return err
		}
		var sum store.AudienceMixStats
		for ctx.Err() == nil {
			st, err := a.Store.AudienceMixStep(ctx, time.Now(), mc.WindowDays, mc.Batch)
			if err != nil {
				return err
			}
			sum.Accounts += st.Accounts
			sum.Records += st.Records
			sum.Unchanged += st.Unchanged
			sum.Tombstones += st.Tombstones
			sum.Skipped += st.Skipped
			ametrics.AudienceMix.WithLabelValues("record").Add(float64(st.Records))
			ametrics.AudienceMix.WithLabelValues("unchanged").Add(float64(st.Unchanged))
			ametrics.AudienceMix.WithLabelValues("tombstone").Add(float64(st.Tombstones))
			ametrics.AudienceMix.WithLabelValues("skipped").Add(float64(st.Skipped))
			if st.Finished {
				break
			}
			if st.Busy {
				return nil // another pod holds the run; checked again next time
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		end, _, _ := store.AudienceWindow(time.Now(), a.Store.Loc, mc.WindowDays)
		ametrics.AudienceMixWindow.Set(float64(end.Unix()))
		slog.Info("analysis: audience mixes worked out", "accounts", sum.Accounts, "records", sum.Records, "unchanged", sum.Unchanged,
			"tombstones", sum.Tombstones, "skipped", sum.Skipped)
		return nil
	})
}

// keywordActions reads the portal's keyword actions
// (portal.keyword_actions.v1, contracts v1.10.0) in their own consumer
// group and applies each once (discover.Actions), publishing the changes.
func (a *App) keywordActions(ctx context.Context) error {
	d := a.Cfg.Analysis.Keywords.Discover
	c, err := ingest.NewKeywordActions(ingest.KeywordActionsConfig{Kafka: a.Kafka, Group: d.Actions.ConsumerGroup,
		Apply: &discover.Actions{Store: a.Store, Cfg: d}})
	if err != nil {
		return err
	}
	// Those applied before outcomes were published.
	n, err := a.Store.AnswerKeptKeywordActions(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		slog.Info("analysis: keyword actions applied before are answered", "actions", n)
	}
	return c.Run(ctx)
}

// clientSources reads each portal organisation's set of pages
// (portal.client_sources.v1, contracts v1.13.0, owner D-102) in its own
// consumer group, stores each record (applying it while
// analysis.client_sources.apply is on) and answers it on
// analysis.client_sources_applied.v1. It never makes an agent login for an
// organisation.
func (a *App) clientSources(ctx context.Context) error {
	c := a.Cfg.Analysis.Clients
	cs, err := ingest.NewClientSources(ingest.ClientSourcesConfig{Kafka: a.Kafka, Group: c.ConsumerGroup, Store: a.Store, Apply: c.Apply})
	if err != nil {
		return err
	}
	return cs.Run(ctx)
}

// clientSourcesTotals counts the pages the portal's organisations list,
// their comments and posts a day over the last 30 whole days and their
// estimated AI cost a day at real-time prices (owner D-102), at start and
// then daily, into sb_analysis_client_sources_pages,
// _comments_per_day and _est_usd_per_day. Totals only: no organisation or
// page ID is logged. Every ingest pod counts the same totals.
func (a *App) clientSourcesTotals(ctx context.Context) error {
	return Every(ctx, "client-sources-totals", 24*time.Hour, func(ctx context.Context) error {
		r, err := a.Store.ClientSourcesReport(ctx, time.Now(), ClientSourcesDays, ClientSourcesCostDays)
		if err != nil {
			return err
		}
		ametrics.ClientSourcesPages.Set(float64(r.Total.Pages))
		ametrics.ClientSourcesDays.Set(float64(r.CommentDays))
		if r.CommentDays > 0 {
			ametrics.ClientSourcesComments.Set(r.Total.CommentsPerDay)
		} else {
			ametrics.ClientSourcesComments.Set(math.NaN()) // not measured yet, never a quiet 0
		}
		ametrics.ClientSourcesUSD.Set(r.Total.USDPerDay)
		slog.Info("analysis: the portal's organisation sets counted", ClientSourcesLog(r)...)
		return nil
	})
}

// ClientSourcesLog is the report's totals as log attributes: counts only,
// no organisation or page ID. Comments are "not yet measured" while the
// comment network covers no whole day, and the cost is then posts only.
func ClientSourcesLog(r store.ClientSourcesReport) []any {
	t := r.Total
	attrs := []any{"organisations", len(r.Orgs), "pages", t.Pages, "no_collection_yet", t.NotCollected, "ours", t.Ours,
		"posts_per_day", Round2(t.PostsPerDay), "comment_days", r.CommentDays, "days", r.Days}
	if r.CommentDays > 0 {
		attrs = append(attrs, "with_comments", t.WithComments, "comments_per_day", Round2(t.CommentsPerDay),
			"est_usd_per_day", Round2(t.USDPerDay))
	} else {
		attrs = append(attrs, "comments", "not yet measured", "est_usd_per_day_posts_only", Round2(t.USDPerDay))
	}
	for _, c := range r.Routes {
		attrs = append(attrs, "usd_per_"+c.Route, c.USDPerItem, c.Route+"_basis", c.Basis)
	}
	return attrs
}

// The client sources report's windows: counts over the last 30 whole days,
// the cost per item over the last 7.
const (
	ClientSourcesDays     = 30
	ClientSourcesCostDays = 7
)

// Round2 rounds to two decimals, for logs.
func Round2(f float64) float64 { return math.Round(f*100) / 100 }

// faceActions reads the portal's face actions (portal.face_actions.v1,
// REQ-028 F5) in their own consumer group and applies each once, with the
// same rules as the CLI's; the face publish job sends what they change.
func (a *App) faceActions(ctx context.Context) error {
	c, err := ingest.NewFaceActions(ingest.FaceActionsConfig{Kafka: a.Kafka, Group: a.Cfg.Analysis.Faces.Actions.ConsumerGroup,
		Apply: &faceactions.Applier{Store: a.Store}})
	if err != nil {
		return err
	}
	return c.Run(ctx)
}

// personalErasures reads lifecycle.erasure.v1 (the owner's D-098) in its
// own consumer group, and every minute counts the requests waiting and, in
// apply mode with analysis.erasure.hash_key, applies those record mode kept
// (oldest first) and answers those finished
// (lifecycle.erasure_outcomes.v1). With analysis.erasure.withdrawn_media it
// also reads the media files a collector withdrew, and applies those record
// mode noted. Applying is idempotent, so replicas may share it. Never logs a
// subject's ID.
func (a *App) personalErasures() []func(context.Context) error {
	cfg := a.Cfg.Analysis
	consume := func(ctx context.Context) error {
		c, err := ingest.NewErasures(ingest.ErasuresConfig{Kafka: a.Kafka, Group: cfg.Erasure.ConsumerGroup, Store: a.Store,
			Consumer: cfg.Media.Consumer})
		if err != nil {
			return err
		}
		return c.Run(ctx)
	}
	if cfg.Erasure.HashKey == "" {
		slog.Warn("analysis: analysis.erasure.hash_key is not set: personal-data erasures (D-098) are kept, not applied, until it is")
	}
	// Known from the start, so that the first refusal is seen as an increase.
	for _, r := range store.ErasureAnswers {
		ametrics.ErasureAnswers.WithLabelValues(r).Add(0)
	}
	pending := func(ctx context.Context) error {
		return Every(ctx, "erasure-pending", time.Minute, func(ctx context.Context) error {
			if cfg.Erasure.Mode == config.ErasureApply {
				n, err := a.Store.ApplyPendingErasures(ctx, 20, cfg.Media.Consumer)
				if n > 0 {
					slog.Info("analysis: waiting personal-data erasures applied", "requests", n)
				}
				if err != nil {
					return err
				}
				if n, err = a.Store.ApplyWithdrawnMedia(ctx, cfg.Media.Consumer); err != nil {
					return err
				}
				if n > 0 {
					ametrics.WithdrawnMedia.WithLabelValues("erased").Add(float64(n))
					slog.Info("analysis: waiting withdrawn sound covers erased", "covers", n)
				}
				if cfg.Erasure.HashKey != "" {
					if err := a.answerErasures(ctx); err != nil {
						return err
					}
				}
			}
			n, err := a.Store.PendingErasures(ctx)
			if err != nil {
				return err
			}
			ametrics.ErasuresPending.Set(float64(n))
			if n > 0 && cfg.Erasure.Mode == config.ErasureApply && cfg.Erasure.HashKey == "" {
				slog.Error("analysis: personal-data erasures wait for analysis.erasure.hash_key", "requests", n)
			}
			return nil
		})
	}
	fns := []func(context.Context) error{consume, pending}
	if cfg.Erasure.WithdrawnMedia {
		fns = append(fns, func(ctx context.Context) error {
			c, err := ingest.NewWithdrawnMedia(ingest.WithdrawnMediaConfig{Kafka: a.Kafka, Group: cfg.Erasure.WithdrawnGroup,
				Store: a.Store, Consumer: cfg.Media.Consumer})
			if err != nil {
				return err
			}
			return c.Run(ctx)
		})
	}
	return fns
}

// answerErasures queues the answers of the erasures that are finished or
// refused, and counts those still to go out.
func (a *App) answerErasures(ctx context.Context) error {
	answers, err := a.Store.AnswerErasures(ctx, 500)
	if err != nil {
		return err
	}
	for result, n := range answers {
		ametrics.ErasureAnswers.WithLabelValues(result).Add(float64(n))
	}
	if len(answers) > 0 {
		slog.Info("analysis: personal-data erasures answered", "answers", answers)
	}
	n, err := a.Store.UnansweredErasures(ctx)
	if err != nil {
		return err
	}
	ametrics.ErasureUnanswered.Set(float64(n))
	return nil
}
