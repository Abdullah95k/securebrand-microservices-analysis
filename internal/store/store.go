// Package store is the analysis service's Postgres layer (schema
// "analysis"): content and its analyses, the work queue, provider requests,
// the outbox, media jobs, the entity registry, rollups, erasure and the
// agent's read-only access.
package store

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	analysismigrations "github.com/abdullah95k/securebrand-microservices-analysis/migrations"
)

// Store is the analysis database.
type Store struct {
	DB *pgxpool.Pool
	// Loc is the timezone of rollup and budget days (Asia/Baghdad).
	Loc *time.Location
	// ErasureMode is analysis.erasure.mode: "apply", "record" or "off".
	// Anything but "apply" deletes nothing (empty acts as "record").
	ErasureMode string
	// ErasureKey is analysis.erasure.hash_key: it keys the hash an erased
	// account is remembered by (SubjectHash). Without it no account can be
	// erased (D-098), and none is looked up.
	ErasureKey []byte
	// Replaced, when set, counts records that named an erased account
	// as they arrived, by kind (items, pictures, profiles, candidates).
	Replaced func(kind string, n int)
	// FBResults is analysis.media.facebook_results.publish: the results of
	// the files fbs announces on its own topic go out on analysis.media.v1
	// too. FBResult, when set, counts them by outcome (FBSent, ...).
	FBResults bool
	FBResult  func(outcome string, n int)
	// PagesFirst is analysis.media.pages_first: a page's own waiting
	// picture is marked (media_jobs.page), so the workers can take it before
	// all commenters' pictures. So are files that posts wait for (PostWait).
	PagesFirst bool
	// ChosenPictures are the platforms whose pictures on comments are read
	// only once their comment is chosen for reading (analysis.media.
	// chosen_comments); storing such a comment wakes its pictures.
	ChosenPictures []string
	// CommentShare is analysis.comments.sample_share: the share of new
	// comments stored and analysed (0 = all).
	CommentShare float64
	// CommentTop is analysis.comments.always_top: each post's top comments
	// by likes plus replies are read (RankComments); while it is set, a
	// comment in none of the groups read is held, unread, with its counts
	// (0 = off: not stored, as before).
	CommentTop int
	// RankKeep is analysis.comments.ranks.keep: how many of a post's comments
	// keep their counts, its best (TrimRanks; 0: all of them). RankMin is
	// the least score that keeps them (config.AnalysisComments.RankMin).
	RankKeep int
	RankMin  int64
	// ShortHolds is analysis.comments.short_holds: a held comment's record
	// is kept without its empty fields and those that are columns.
	ShortHolds bool
	// FullOwn is analysis.comments.full.own_pages: the organisations' own
	// pages belong to the set read in full (fullKeys).
	FullOwn bool
	// HoldsGo is analysis.comments.pieces.drop: held comments leave once
	// ClickHouse has them (DropPiece). So a comment that isn't here may have
	// been: its rank says that it was deleted, the comment network that it
	// came before, and one among its post's top ones is fetched.
	HoldsGo bool
	// OldTopsWait, when set (analysis.backpressure.hold_old_top), reports
	// whether the queue is too full for old comments that only their place
	// among their post's top ones would have read (setTopsAside).
	OldTopsWait func(context.Context) bool
	// OldTopStays, when set (analysis.comments.old_waiting.set_aside), reports
	// whether such a comment is read all the same, for the page it is on or for
	// what it names.
	OldTopStays func(*core.Item) bool
	// Found sets how an item was found and which names of the registry its text
	// has (pipeline.Found), for a stored result that goes out again: they
	// aren't stored. Nil: it goes out without them.
	Found func(*core.Item, *core.Provenance)
	// Named, when set (analysis.entities.publish_named), gives the names of
	// the registry that stand clearly in an item's text, for each result that
	// goes out; the string is the name of the account it is on.
	Named func(*core.Item, string) []entities.Entity

	// ReadGoes is analysis.comments.read_leaves: comments that were read
	// leave, or have left, once ClickHouse is proven to have them and their
	// readings (LeaveComments), so one that comes again is first looked up
	// among those that have left.
	ReadGoes bool
	// NamesLimit is analysis.tracked_names.daily_limit while its apply is
	// on: how many comments a day may be read only because they hold a name
	// the portal's organisations follow (D-112; 0: none). NamesHeldDays
	// (held_days): how far back the comments held unread are read for one; 0:
	// only what comes in from now on.
	NamesLimit    int64
	NamesHeldDays int
	// HistoryAfter is analysis.history.after: how old an item was when it
	// came to be history. NewestFirst (history.newest_first): history is
	// claimed in its own order (claimOld): what was published within OldFirst
	// (history.first_within) first, posts before comments, each the newest
	// published first, instead of the longest waiting first.
	HistoryAfter time.Duration
	NewestFirst  bool
	OldFirst     time.Duration
	// PostsFirst is analysis.batch.posts_first: a batch claim of the comment
	// route takes the new short posts waiting before any comment.
	PostsFirst bool
	// SampleFirst is the part of a round's claim of comments that the waiting
	// comments of the sample may take before the others (0: they wait behind
	// them), and TopLater the score under which a waiting top comment goes
	// behind everything new (0: none does; analysis.comments.sample_first).
	SampleFirst float64
	TopLater    int64
	// CompanyWait is analysis.batch.comments_wait: how long a new comment of
	// the top or the sample waits for others of its post (0: none does).
	CompanyWait time.Duration
	// TitleWait is analysis.batch.title_wait: how long a new YouTube post with a
	// title alone waits for its description (0: it doesn't).
	TitleWait time.Duration
	// PostWait is analysis.media_context's rule for posts that aren't whole yet.
	PostWait PostWait
	// EmbedEnabled is analysis.embed.enabled: analysed posts and comments
	// are queued in analysis.embed_queue for the embed role.
	EmbedEnabled bool
	// KeywordOutcomes is analysis.keywords.discover.actions.outcomes: the
	// portal's keyword actions are answered on
	// analysis.keyword_action_outcomes.v1.
	KeywordOutcomes bool
	// AudienceEdges is analysis.audience.enabled: every comment record
	// adds its row to the comment network (D-101 L5a), kept as rows
	// AudienceKeepDays (analysis.audience.keep_days).
	AudienceEdges    bool
	AudienceKeepDays int
	// DialectLabel is analysis.dialect.enabled (D-101 L2b): it labels each
	// comment row's text with the local detector, as a number of
	// analysis.language_values. nil: rows aren't labelled.
	DialectLabel func(text string) int16

	audienceSince atomic.Bool // analysis.audience_since is set (once per process)

	mu     sync.Mutex
	months map[string]bool // partitions known to exist
}

// New wraps a pool.
func New(db *pgxpool.Pool, loc *time.Location) *Store {
	if loc == nil {
		loc = time.UTC
	}
	return &Store{DB: db, Loc: loc, months: map[string]bool{}}
}

// VersionTable is goose's version table for the analysis migrations. It is
// schema-qualified: unqualified, Postgres would look for it in a schema named
// after the user first, and find none in schema "analysis" for a user of
// that name.
const VersionTable = "public.analysis_goose_db_version"

func provider(pool *pgxpool.Pool) (*goose.Provider, *sql.DB, error) {
	db := stdlib.OpenDBFromPool(pool)
	p, err := goose.NewProvider(goose.DialectPostgres, db, patientMigrations{analysismigrations.FS}, goose.WithTableName(VersionTable))
	if err != nil {
		_ = db.Close()
		return nil, nil, fmt.Errorf("analysis store: goose: %w", err)
	}
	return p, db, nil
}

// Migrate applies the analysis migrations. One whose table is in use is
// tried again later (patiently): each is a transaction of its own.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	p, db, err := provider(pool)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	return patiently(ctx, "migrations", func() error {
		if _, err := p.Up(ctx); err != nil {
			return fmt.Errorf("analysis store: migrate: %w", err)
		}
		return nil
	})
}

// MigrateDown rolls back one analysis migration.
func MigrateDown(ctx context.Context, pool *pgxpool.Pool) error {
	p, db, err := provider(pool)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	_, err = p.Down(ctx)
	return err
}

// monthlyTables share the item's creation month as partition key.
var monthlyTables = []string{"content_items", "analyses", "entity_mentions"}

const partitionLock = 4_200_101

// EnsureMonths creates the monthly partitions holding ts for every
// partitioned table, once per process per month.
func (s *Store) EnsureMonths(ctx context.Context, ts ...time.Time) error {
	// Creation is rare: hold the lock while creating, so no caller inserts
	// into a month another caller is still creating.
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range ts {
		m := monthStart(t)
		k := m.Format("2006-01")
		if s.months[k] {
			continue
		}
		if err := s.createMonth(ctx, m); err != nil {
			return err
		}
		s.months[k] = true
	}
	return nil
}

// EnsureWindow creates partitions from monthsBack before now to monthsAhead.
func (s *Store) EnsureWindow(ctx context.Context, now time.Time, monthsBack, monthsAhead int) error {
	var ts []time.Time
	start := monthStart(now).AddDate(0, -monthsBack, 0)
	for m := start; !m.After(monthStart(now).AddDate(0, monthsAhead, 0)); m = m.AddDate(0, 1, 0) {
		ts = append(ts, m)
	}
	return patiently(ctx, "months", func() error { return s.EnsureMonths(ctx, ts...) })
}

// setLockTimeout ends a transaction's wait for a lock after 30 seconds
// (SQLSTATE 55P03), so a lock held elsewhere fails a write, to be tried
// again, rather than holding its caller indefinitely. SET LOCAL lasts for
// the transaction only, as PgBouncer's transaction pooling requires.
const setLockTimeout = "SET LOCAL lock_timeout = '30s'"

// createMonth makes a month's partitions. Each is made as a table of its own
// and then attached, which waits for nobody who reads or writes the others;
// CREATE TABLE ... PARTITION OF would wait for all of them, a nightly copy
// included, with everybody else behind it.
func (s *Store) createMonth(ctx context.Context, m time.Time) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, ddlLockTimeout); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", partitionLock); err != nil {
			return err
		}
		for _, t := range monthlyTables {
			name := fmt.Sprintf("%s_y%04dm%02d", t, m.Year(), int(m.Month()))
			var exists bool
			if err := tx.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", "analysis."+name).Scan(&exists); err != nil {
				return err
			}
			if exists {
				continue
			}
			ddl := fmt.Sprintf(`CREATE TABLE analysis.%[1]s (LIKE analysis.%[2]s INCLUDING DEFAULTS INCLUDING CONSTRAINTS INCLUDING GENERATED
					INCLUDING STORAGE INCLUDING COMPRESSION);
				ALTER TABLE analysis.%[2]s ATTACH PARTITION analysis.%[1]s FOR VALUES FROM ('%[3]s') TO ('%[4]s')`,
				pgx.Identifier{name}.Sanitize(), pgx.Identifier{t}.Sanitize(),
				m.Format(time.RFC3339), m.AddDate(0, 1, 0).Format(time.RFC3339))
			if _, err := tx.Exec(ctx, ddl); err != nil {
				return fmt.Errorf("analysis store: partition %s: %w", name, err)
			}
		}
		return nil
	})
}

func monthStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// Day is the rollup day (in the store's timezone) of t.
func (s *Store) Day(t time.Time) time.Time {
	l := t.In(s.Loc)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, time.UTC)
}

// DayStart is the instant a day (in the store's timezone) starts.
func (s *Store) DayStart(t time.Time) time.Time {
	l := t.In(s.Loc)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, s.Loc)
}
