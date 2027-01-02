package config

import (
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	// Timezone data for analysis.timezone: the distroless image has none.
	_ "time/tzdata"

	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"
)

// Analysis configures sb-analysis, the platform-neutral content analysis
// service (docs/design/analysis-service.md).
type Analysis struct {
	// Inputs: "fb" (the Facebook adapter over fb.post.v1, fb.comment.v1,
	// fb.media.ready.v1 and fb.erasure.v1) or "fb-media" (only its
	// fb.media.ready.v1 and fb.erasure.v1, for when fbs publishes its posts
	// and comments through the contract, REQ-018), and/or "content" (the
	// platform's contract: content.post.v1, content.comment.v1,
	// content.media.ready.v1 and content.media.deleted.v1).
	Inputs        []string `koanf:"inputs"`
	ConsumerGroup string   `koanf:"consumer_group"`
	// Postgres: "" uses postgres.dsn (the analysis tables live in schema
	// "analysis", so they can share the fbs database).
	Postgres Postgres `koanf:"postgres"`
	// Timezone of rollup days and budget days.
	Timezone string `koanf:"timezone"`
	// TaxonomyFile and EntitiesSeed: "" uses the embedded files in
	// configs/analysis.
	TaxonomyFile string `koanf:"taxonomy_file"`
	EntitiesSeed string `koanf:"entities_seed"`
	// CalibrationDir holds <model>.yaml calibration maps written by sb-eval.
	CalibrationDir string `koanf:"calibration_dir"`

	Grouping Grouping `koanf:"grouping"`
	// MediaContext: what a post's pictures and videos show goes along when
	// the post and its comments are read.
	MediaContext MediaContext          `koanf:"media_context"`
	Batch        BatchLane             `koanf:"batch"`
	Realtime     RealtimeLane          `koanf:"realtime"`
	Routes       map[string]Route      `koanf:"routes"`
	Urgent       Urgent                `koanf:"urgent"`
	Providers    map[string]Provider   `koanf:"providers"`
	Pricing      map[string]ModelPrice `koanf:"pricing"`
	Budget       AnalysisBudget        `koanf:"budget"`
	RateLimit    AnalysisRateLimit     `koanf:"rate_limit"`
	// Ingest is how the input topics are read.
	Ingest AnalysisIngest `koanf:"ingest"`
	// Backpressure caps the analysis queue: at MaxQueue items ingest stops
	// taking new comments (they wait in Kafka) until the queue is down to
	// ResumeQueue. Posts, media and erasures keep flowing.
	Backpressure AnalysisBackpressure `koanf:"backpressure"`
	Comments     AnalysisComments     `koanf:"comments"`
	History      AnalysisHistory      `koanf:"history"`
	Past         AnalysisPast         `koanf:"past_readings"`
	Media        AnalysisMedia        `koanf:"media"`
	Embed        AnalysisEmbed        `koanf:"embed"`
	Vectors      AnalysisVectors      `koanf:"vectors"`
	Faces        AnalysisFaces        `koanf:"faces"`
	Keywords     AnalysisKeywords     `koanf:"keywords"`
	Candidates   AnalysisCandidates   `koanf:"candidates"`
	Location     AnalysisLocation     `koanf:"location"`
	Audience     AnalysisAudience     `koanf:"audience"`
	Dialect      AnalysisDialect      `koanf:"dialect"`
	Clients      AnalysisClients      `koanf:"client_sources"`
	Names        AnalysisNames        `koanf:"tracked_names"`
	Brands       AnalysisBrands       `koanf:"tracked_brands"`
	Privacy      AnalysisPrivacy      `koanf:"privacy"`
	Erasure      AnalysisErasure      `koanf:"erasure"`
	Rollups      Rollups              `koanf:"rollups"`
	Limits       AnalysisLimits       `koanf:"limits"`
	Topics       AnalysisTopics       `koanf:"topics"`
	Answers      AnalysisAnswers      `koanf:"answers"`
	Entities     AnalysisEntities     `koanf:"entities"`
	Bots         AnalysisBots         `koanf:"bots"`
}

// AnalysisVectors configures the role vectors (the owner's D-153 and D-156,
// docs/design/text-vectors.md): a vector for every text the platform's
// ClickHouse keeps, made by an outside model and published for ClickHouse.
type AnalysisVectors struct {
	Enabled bool `koanf:"enabled"`
	// Provider is an openai_compat provider in analysis.providers, Model its
	// name for the model, and Name the model's name beside each vector.
	Provider string `koanf:"provider"`
	Model    string `koanf:"model"`
	Name     string `koanf:"name"`
	// Dims is a vector's length, CommentDims that of a comment's. ClickHouse
	// has a table for each length.
	Dims        int `koanf:"dims"`
	CommentDims int `koanf:"comment_dims"`
	// Which texts get one: posts, what the AI read, saw and heard in pictures
	// and videos, comments.
	Posts    bool `koanf:"posts"`
	Media    bool `koanf:"media"`
	Comments bool `koanf:"comments"`
	// Older: those from before the job began too, behind the new ones.
	Older bool `koanf:"older"`
	// Every is how often new texts are looked for.
	Every time.Duration `koanf:"every"`
	// Batch is how many texts one request has at most, AtOnce how many
	// requests run side by side, Timeout how long one may take.
	Batch   int           `koanf:"batch"`
	AtOnce  int           `koanf:"at_once"`
	Timeout time.Duration `koanf:"timeout"`
	// DailyUSD is what the vectors may cost a day, beside budget.daily_usd.
	DailyUSD float64 `koanf:"daily_usd"`
	// RowsPerHour is how many rows the job reads in ClickHouse an hour at most.
	RowsPerHour uint64 `koanf:"rows_per_hour"`
}

// AnalysisEmbed configures the embed role (D-086, the owner, 20 Dec 2026):
// analysed posts and comments are turned into vectors, kept with pgvector
// in analysis.embeddings. By a local model on the cluster's CPUs
// (text-embeddings-inference serving BAAI/bge-m3; no outside vendor, no
// bill), or, since D-094 (the owner, 20 Dec 2026), by OpenAI's embeddings
// API (Provider).
type AnalysisEmbed struct {
	// Enabled queues analysed items for embedding and runs the embed role.
	Enabled bool `koanf:"enabled"`
	// Provider: "" calls the own embedding server at URL; otherwise the
	// name of an openai_compat provider in analysis.providers (openai),
	// whose /embeddings endpoint is called with its key. Text sent out
	// follows analysis.privacy, as the analysis prompts do.
	Provider string `koanf:"provider"`
	// URL is the own embedding server (its /embed endpoint is called); the
	// chart sets it when embed.enabled.
	URL string `koanf:"url"`
	// Model names the model, kept with each vector (bge-m3 on the own
	// server; text-embedding-3-large from OpenAI).
	Model string `koanf:"model"`
	// Dims is the vector length (bge-m3: 1024); the table's column is made
	// with it, an outside provider is asked for it (OpenAI's dimensions),
	// and an answer of another length is refused.
	Dims int `koanf:"dims"`
	// DailyUSD is the outside provider's budget line (route embed), inside
	// analysis.budget.daily_usd (0 = only the daily total). Unused with the
	// own server, which has no bill.
	DailyUSD float64 `koanf:"daily_usd"`
	// SkipOld leaves old items (analysis.history) without an embedding. They
	// stay in analysis.embed_queue, marked old, so they can be found, and
	// are embedded, behind the new ones, once this is off again.
	SkipOld bool `koanf:"skip_old"`
	// Batch is how many texts go in one request; MaxChars cuts a text
	// (the server also truncates to the model's 8192 tokens).
	Batch    int `koanf:"batch"`
	MaxChars int `koanf:"max_chars"`
	// Poll and IdlePoll: the wait after an empty queue, doubling to
	// IdlePoll. Lease: how long a claimed batch is held. Timeout: one
	// request to the server.
	Poll     time.Duration `koanf:"poll"`
	IdlePoll time.Duration `koanf:"idle_poll"`
	Lease    time.Duration `koanf:"lease"`
	Timeout  time.Duration `koanf:"timeout"`
}

// AnalysisFaces configures faces in images and video frames (REQ-028, the
// owner's D-095): the face server (OpenCV's YuNet and SFace on CPU, the
// chart's faces.enabled) finds each face and gives its vector and crop. F1
// adds the server and its client; from F2 the media worker sends it every
// image it analyses and stores the faces kept (analysis.faces, its crops in
// Bucket). The settings go with each request, so they change without a new
// image.
type AnalysisFaces struct {
	// Enabled turns faces on; the chart sets it, with URL, when
	// faces.enabled.
	Enabled bool   `koanf:"enabled"`
	URL     string `koanf:"url"`
	// Timeout: one request to the server.
	Timeout time.Duration `koanf:"timeout"`
	// What is kept: a face whose short side at full size is at least
	// MinFacePx pixels, at the detector's MinScore or above, turned no
	// further than MaxYaw (the nose's distance from the middle of the eyes,
	// in eye distances: 0 facing the camera, about 0.5 in profile), at
	// least MinSharpness (the variance of the Laplacian of its 112x112
	// crop; 0 = off until F2 measures real faces), and at most MaxFaces per
	// image, the largest first. The others are counted.
	MinFacePx    int     `koanf:"min_face_px"`
	MinScore     float64 `koanf:"min_score"`
	MaxYaw       float64 `koanf:"max_yaw"`
	MinSharpness float64 `koanf:"min_sharpness"`
	MaxFaces     int     `koanf:"max_faces"`
	// DetectMaxSide: faces are looked for on a copy whose long side is at
	// most this many pixels; boxes, crops and vectors use the full image.
	DetectMaxSide int `koanf:"detect_max_side"`
	// CropQuality: the JPEG quality of the 112x112 crops.
	CropQuality int `koanf:"crop_quality"`
	// Bucket holds the crops (the master: securebrand-prod-faces, kept
	// forever; the chart reads S3_BUCKET_FACES from platform-credentials).
	// Without it the media worker says so and finds no faces.
	Bucket string `koanf:"bucket"`
	// RetryAfter: a file whose faces couldn't be looked for (the server
	// unreachable or failing, or the crops not written) goes back to the
	// queue for this long without losing a try; near its deadline it is
	// analysed without its faces.
	RetryAfter time.Duration `koanf:"retry_after"`
	// FrameSide: with faces on, a video's frames are taken this large (long
	// side, in pixels) for the face server, and shrunk to
	// media.video.frame_side for the vision call: ffmpeg still runs once.
	FrameSide int `koanf:"frame_side"`
	// VideoDedupe keeps only the best face (by quality) of each person in a
	// video, with its frame's time; the others are counted as duplicate.
	// Two faces of one video are the same person at VideoSame or above
	// (cosine similarity). Off: every frame's faces are kept.
	VideoDedupe bool    `koanf:"video_dedupe"`
	VideoSame   float64 `koanf:"video_same"`
	// AvatarDailyCap: commenters' profile pictures (the owner's D-097) sent
	// for their faces a day (the store's day), all media pods together; a
	// safety valve for the first backlog. Over it, a picture waits for the
	// next day. 0: commenters' pictures aren't checked.
	AvatarDailyCap int `koanf:"avatar_daily_cap"`
	// AvatarFirst: whose pictures use AvatarDailyCap first.
	AvatarFirst AvatarFirst `koanf:"avatar_first"`
	// Match: known people and unknown groups (F3).
	Match FaceMatch `koanf:"match"`
	// Actions: the portal's face actions (portal.face_actions.v1, F5).
	Actions AnalysisFaceActions `koanf:"actions"`
}

// AvatarFirst chooses whose profile pictures use the day's
// avatar_daily_cap first, for when more commenters' pictures come than it
// lets through before their files are deleted (the master, 26 Dec 2026).
// First: a person our team named, an account a client follows, an account
// with no comment here (it may be a new page), and a commenter with at
// least Comments comments or on at least Pages pages. The others get what
// the first leave.
type AvatarFirst struct {
	// Enabled looks each commenter up and counts them; it changes nothing.
	Enabled bool `koanf:"enabled"`
	// Apply makes the others wait, and leaves out those there is no room
	// for before their file's deadline.
	Apply    bool `koanf:"apply"`
	Comments int  `koanf:"comments"`
	Pages    int  `koanf:"pages"`
}

// AnalysisFaceActions configures the portal's face actions (REQ-028 F5;
// portal.face_actions.v1, contracts v1.9.0): what a person does on faces
// in the portal or the staff console. When Enabled, and faces are on, the
// media role reads the topic in its own consumer group, ConsumerGroup,
// from the start, and applies each action once with the same rules as the
// CLI's actions (sb-analysis faces). Every action shape is built (F5
// part 2), and the platform has made the topic with read access for
// analysis (platform #265); off by default until the master turns it on.
type AnalysisFaceActions struct {
	Enabled       bool   `koanf:"enabled"`
	ConsumerGroup string `koanf:"consumer_group"`
}

// FaceMatch configures how a stored face finds its person and its unknown
// group (REQ-028 F3; design note section 4). Similarities are cosine,
// within one embedder. The thresholds are a cautious start until the
// calibration (about 500 labelled pairs) sets them.
type FaceMatch struct {
	// Link: a face at least this alike to a known person's reference face
	// is linked to them, when AutoLink is on; until then (the master: the
	// calibration first) it is a possible match, as from Possible up.
	Link     float64 `koanf:"link"`
	Possible float64 `koanf:"possible"`
	AutoLink bool    `koanf:"auto_link"`
	// Join: a face joins the unknown group of its nearest faces when at
	// least two of its Neighbours nearest in that group are this alike to
	// it, and all the group's faces JoinMean on average; else it starts a
	// new group. JoinOne: for a group of one face (or of copies of one
	// picture), where a single likeness decides. It never joins a group
	// holding another face of its own picture. Join and JoinOne are set for
	// 100,000 stored faces and rise by JoinRise for each tenfold above that:
	// strangers above a fixed line grow with the faces.
	Join     float64 `koanf:"join"`
	JoinOne  float64 `koanf:"join_one"`
	JoinMean float64 `koanf:"join_mean"`
	JoinRise float64 `koanf:"join_rise"`
	// Regroup groups the faces stored before again, under the lines set
	// now: a round number, 0 for none; each number runs once, a higher one
	// starts again. RegroupBack puts that round back instead (and no round
	// up to it is started). RegroupBatch: faces a step, one step every
	// Every at most.
	Regroup      int `koanf:"regroup"`
	RegroupBack  int `koanf:"regroup_back"`
	RegroupBatch int `koanf:"regroup_batch"`
	// The clean-up of the groups linked to a named person (store.CleanFaces):
	// CleanCheck counts at each start what it would do, and changes nothing.
	// Clean does it: a round number, 0 for none; each number runs once.
	// CleanBack puts that round back instead (and no round up to it is
	// started).
	CleanCheck bool `koanf:"clean_check"`
	Clean      int  `koanf:"clean"`
	CleanBack  int  `koanf:"clean_back"`
	// Merge: two groups whose centres are this alike, and their faces
	// JoinMean on average, are proposed for a merge (two groups of one face
	// from JoinOne), never merged by themselves.
	Merge      float64 `koanf:"merge"`
	Neighbours int     `koanf:"neighbours"`
	// SingleDays: a group of one face not seen for this long leaves the
	// search index (the proposals job still finds it by its centre).
	SingleDays int `koanf:"single_days"`
	// Batch faces matched per round, a round every Every while faces wait;
	// the proposals job every ProposeEvery.
	Batch        int           `koanf:"batch"`
	Every        time.Duration `koanf:"every"`
	ProposeEvery time.Duration `koanf:"propose_every"`
}

// AnalysisKeywords configures the keyword variants (the owner, 20 Dec
// 2026): every keyword of the owner's list is shown to a model, which
// gives the other ways people write it (Iraqi dialect, Arabizi, nicknames,
// misspellings, Kurdish, hashtags). Collectors get them on
// analysis.keyword_variants.v1; only new or changed keywords are run.
type AnalysisKeywords struct {
	// File is the owner's list, keywords.tsv from the Secret keyword-list
	// (never in git): "keyword<TAB>language", or
	// "keyword<TAB>language<TAB>group", one per line. "" turns the job off;
	// a file not there yet makes it wait.
	File string `koanf:"file"`
	// Every is how often the file is read again and new keywords run.
	Every time.Duration `koanf:"every"`
	// Route: provider and model of the variants, and their budget line
	// (daily_usd), within analysis.budget.daily_usd.
	Route Route `koanf:"route"`
	// PerRequest is how many keywords go in one request; MaxVariants caps
	// the variants kept per keyword.
	PerRequest  int `koanf:"per_request"`
	MaxVariants int `koanf:"max_variants"`
	// Discover: the keyword list that grows (REQ-027).
	Discover AnalysisDiscover `koanf:"discover"`
}

// AnalysisEveryday finds everyday words among the discovered terms and the
// variants (the platform, 2 January 2027): once a day, after the count, how
// often each stands in the posts of accounts tied to Iraq against those of
// accounts from abroad. The lift can't tell, as nearly all our items are
// Iraqi. Counts only.
type AnalysisEveryday struct {
	// Enabled compares and keeps the counts; nothing changes for the
	// collectors. Apply: an everyday word goes out as ambiguous (counted only
	// beside another term, never searched), a new term waits until it has been
	// compared, and an account found by an everyday word isn't found by a
	// keyword (candidate scores). Turned off, all goes back to what the model
	// said. A term a person pinned stays as it is.
	Enabled bool `koanf:"enabled"`
	Apply   bool `koanf:"apply"`
	// Days: the posts compared.
	Days int `koanf:"days"`
	// Times: an everyday word is less than this many times as frequent at
	// accounts tied to Iraq, and stands in at least MinPosts posts of at least
	// MinAccounts accounts from abroad (with fewer it brings next to nothing
	// from there, and stays as the model said).
	Times       float64 `koanf:"times"`
	MinPosts    int     `koanf:"min_posts"`
	MinAccounts int     `koanf:"min_accounts"`
}

// AnalysisDiscover configures the keyword list that grows (REQ-027, the
// owner's D-094; the master's answers of 20 Dec 2026). Once a day the
// hashtags and short phrases of items matched to a keyword group (the
// owner's list, its variants, and mentions of the tracked entity whose ID
// is the group) are counted, held D-093 comments included, and the terms
// that keep coming back or are rising become candidates, as do entities
// approved in the last week found in those items. Discovered terms never
// count as a match themselves (no drift). Counts only: no item text is
// stored, and the owner's list is never logged.
type AnalysisDiscover struct {
	// Enabled runs the daily count on the component of the scheduled jobs
	// (rollup role); it needs the owner's list (analysis.keywords.file).
	Enabled bool `koanf:"enabled"`
	// Every: how often the job looks for a day to count. Settle: a day is
	// counted this long after it ends (Iraq time), so late items are in.
	// BackfillDays: on the first run, the days before yesterday counted too
	// (7 give the rising terms their baseline at once).
	Every        time.Duration `koanf:"every"`
	Settle       time.Duration `koanf:"settle"`
	BackfillDays int           `koanf:"backfill_days"`
	// Support for a hashtag or a phrase, over all the days counted (the
	// owner's D-095: 5 matched items in all, no window): items, authors
	// and sources (accounts or pages); MinLift: a phrase's share of the
	// group's matched items over its share of all items, on the days it
	// was seen.
	MinItems   int     `koanf:"min_items"`
	MinAuthors int     `koanf:"min_authors"`
	MinSources int     `koanf:"min_sources"`
	MinLift    float64 `koanf:"min_lift"`
	// Rising: today's items at least RisingFactor times the average of the
	// 7 days before, and at least RisingMinItems today (only once those 7
	// days are counted).
	RisingFactor   float64 `koanf:"rising_factor"`
	RisingMinItems int     `koanf:"rising_min_items"`
	// MinEntityItems: an approved entity's name in at least this many of a
	// group's matched items in all.
	MinEntityItems int `koanf:"min_entity_items"`
	// MaxWords: the longest phrase. MinDailyItems and MaxDailyTerms: what
	// is kept per group and day (at least this many items; the most
	// frequent first, at most this many). MaxCandidates: new or updated
	// candidates per group per pass, the most items first.
	MaxWords      int `koanf:"max_words"`
	MinDailyItems int `koanf:"min_daily_items"`
	MaxDailyTerms int `koanf:"max_daily_terms"`
	MaxCandidates int `koanf:"max_candidates"`
	// MaxDailyTotals: the terms of a group and day added to the running
	// totals (at least one item; the most frequent first).
	MaxDailyTotals int `koanf:"max_daily_totals"`
	// MaxTermsInMemory bounds the count's memory: past it, terms seen once
	// so far that day are dropped (a term may then count one item short).
	MaxTermsInMemory int `koanf:"max_terms_in_memory"`

	// The model check, on the keywords route (analysis.keywords.route and
	// its budget line): PerRequest candidates in one request, at most
	// MaxRequests a pass. Snippets extracts of SnippetRunes each go with a
	// candidate, from the items of its group of the last SnippetDays days
	// that analysis reads (never a comment held unread), contact details
	// masked; none are stored.
	PerRequest   int `koanf:"per_request"`
	MaxRequests  int `koanf:"max_requests"`
	Snippets     int `koanf:"snippets"`
	SnippetRunes int `koanf:"snippet_runes"`
	SnippetDays  int `koanf:"snippet_days"`
	// Accepted: the model accepts it, with a relevance of at least
	// MinRelevance, and it is neither generic, spam nor unsafe.
	MinRelevance float64 `koanf:"min_relevance"`
	// AskAgainAfter: a rejected term is not asked again for this long,
	// unless its items reach EvidenceFactor times those it was rejected
	// on. RecheckAfter: an accepted term is asked again after this long.
	AskAgainAfter  time.Duration `koanf:"ask_again_after"`
	RecheckAfter   time.Duration `koanf:"recheck_after"`
	EvidenceFactor float64       `koanf:"evidence_factor"`
	// Active terms: accepted and matched in the last ExpireAfter (45 days,
	// D-095). No cap by default (D-095): MaxPerGroup and MaxActive, when
	// above 0, keep only the best of a group, and in all, by score (an
	// emergency lever). A pinned term is always active, outside any cap; a
	// blocked one never.
	ExpireAfter time.Duration `koanf:"expire_after"`
	MaxPerGroup int           `koanf:"max_per_group"`
	MaxActive   int           `koanf:"max_active"`
	// Publish: active terms go out on analysis.discovered_keywords.v1
	// (a record each; a tombstone when one stops being active). Off, the
	// changes wait and go out once it is on (REQ-027 PR 3).
	Publish bool `koanf:"publish"`
	// Everyday: words of ordinary news kept from counting alone.
	Everyday AnalysisEveryday `koanf:"everyday"`
	// Actions: the portal's keyword actions (portal.keyword_actions.v1,
	// contracts v1.10.0).
	Actions AnalysisKeywordActions `koanf:"actions"`
}

// AnalysisKeywordActions configures the portal's keyword actions: add,
// pin, unpin, block, unblock and remove a discovered term. When Enabled,
// the ingest role reads portal.keyword_actions.v1 in its own consumer
// group, ConsumerGroup, from the start, and applies each action once
// (with the discovery settings above: expire_after, ask_again_after, the
// caps and publish), whether or not the daily discovery runs. On by
// default: the platform made the topic and gave analysis read access on
// 20 Dec 2026 (platform #266).
type AnalysisKeywordActions struct {
	Enabled       bool   `koanf:"enabled"`
	ConsumerGroup string `koanf:"consumer_group"`
	// Outcomes: every action is answered on
	// analysis.keyword_action_outcomes.v1 (contracts v1.17.0), those applied
	// before it was on too, once. Off until the platform has the topic.
	Outcomes bool `koanf:"outcomes"`
}

// AnalysisCandidates configures the candidate scores (the owner, 20 Dec
// 2026): every account a discovery source finds (discovery.candidate.v1)
// gets a relevance score on analysis.candidate_score.v1, and collectors
// check the best ones first. Nothing is dropped for a low score (D-092).
// Score v1 calls no model: keyword hits (the owner's list and its
// variants), Iraq signals, tracked entities, the evidence's weight and the
// account's analysed posts, with its bio from content.account.v1.
type AnalysisCandidates struct {
	// Enabled: the ingest role reads discovery.candidate.v1 and
	// content.account.v1, and scores the candidates.
	Enabled bool `koanf:"enabled"`
	// Every: how often waiting candidates are scored; Batch: how many in
	// one transaction (a pass takes up to 20 batches).
	Every time.Duration `koanf:"every"`
	Batch int           `koanf:"batch"`
	// RescoreEvery: a candidate is scored again after this long (its
	// posts, the keywords and the tracked entities change); a score that
	// comes out the same is not published again.
	RescoreEvery time.Duration `koanf:"rescore_every"`
	// High and Medium: the bands' lower bounds (0 to 1); below Medium is
	// low.
	High   float64 `koanf:"high"`
	Medium float64 `koanf:"medium"`
	// PostsWindow and PostsLimit: the account's analysed posts read, the
	// newest first (0 posts: not read).
	PostsWindow time.Duration `koanf:"posts_window"`
	PostsLimit  int           `koanf:"posts_limit"`
}

// AnalysisLocation configures where accounts are from (owner D-101,
// docs/master/location-plan.md), from what they state: their own records
// (content.account.v1, read in a consumer group of their own from the
// topic's start) and every commenter's and poster's display name at
// ingest, decided into analysis.account_location.v1.
type AnalysisLocation struct {
	// Enabled: the ingest role reads the accounts' records and names,
	// decides and publishes.
	Enabled bool `koanf:"enabled"`
	// Publish: "all" (the owner's choice, 21 Dec, D-101 point 8): every
	// account with a known location gets its own record; "public": only
	// accounts with a record of their own (pages, channels, monitored
	// profiles), private people counting only in audience shares.
	Publish       string `koanf:"publish"`
	ConsumerGroup string `koanf:"consumer_group"`
	// Every: how often waiting accounts are decided and changed locations
	// published; Batch: how many in one transaction.
	Every time.Duration `koanf:"every"`
	Batch int           `koanf:"batch"`
	// Reread reads every account's newest record once more, from the
	// platform's ClickHouse: Kafka keeps them for a week only. A round
	// number, 0 for none; each number runs once. The rollup role does it,
	// with a login that may read the accounts (the chart's clickhouse.secret).
	Reread int `koanf:"reread"`
}

// AnalysisAudience configures the comment network (owner D-101, L5a,
// docs/master/location-plan.md section 5): every comment record, stored
// or not, adds a row (the post's account, the commenter, the day), from
// which the audience mix is worked out.
type AnalysisAudience struct {
	// Enabled: the ingest role adds the rows and rolls the old ones up.
	Enabled bool `koanf:"enabled"`
	// KeepDays: rows are kept this many Iraq days, then rolled into monthly
	// totals; a comment published before is not counted. At least 31, so
	// a 30-day window is whole; 35 leaves a few days for late readings.
	KeepDays int `koanf:"keep_days"`
	// Every: how often old rows are rolled up and the sizes measured;
	// Batch: rows moved in one transaction.
	Every time.Duration `koanf:"every"`
	Batch int           `koanf:"batch"`
	// Mix: who comments on each account's posts, daily (L5b).
	Mix AnalysisAudienceMix `koanf:"mix"`
}

// AnalysisNames configures the names the portal's organisations follow
// (portal.tracked_names.v1, contracts v1.16.0, owner D-112), read by the
// ingest role in its own consumer group. Enabled, the current set is stored,
// comments are counted by it and each name is judged; none is read for it
// while Apply is off.
type AnalysisNames struct {
	Enabled       bool   `koanf:"enabled"`
	ConsumerGroup string `koanf:"consumer_group"`
	// Apply: comments that hold a name are read (reason brand). Turned by
	// the owner.
	Apply bool `koanf:"apply"`
	// DailyLimit: at most this many comments a day are read only for a
	// name, those that arrive first, then those held unread. HeldDays: how
	// far back the held ones are read.
	DailyLimit int64 `koanf:"daily_limit"`
	HeldDays   int   `koanf:"held_days"`
	// Release and HoldBack are a person's choices about single names, each
	// "<event_id>/<place>": the record's event_id and the name's place in
	// its list, from 0; never the name. A released name is read however
	// common it is; one held back isn't read (in both lists: held back).
	Release  []string `koanf:"release"`
	HoldBack []string `koanf:"hold_back"`
}

// AnalysisBrands configures the brands the portal follows
// (portal.tracked_brands.v1, contracts v1.17.0), read by the ingest role in
// its own consumer group: each is tied to an entity of the registry and
// answered on analysis.tracked_brand_entities.v1.
type AnalysisBrands struct {
	Enabled       bool   `koanf:"enabled"`
	ConsumerGroup string `koanf:"consumer_group"`
}

// NameChoice reads one entry of AnalysisNames.Release or HoldBack.
func NameChoice(s string) (eventID string, place int, err error) {
	i := strings.LastIndexByte(s, '/')
	if i <= 0 {
		return "", 0, fmt.Errorf("%q: want <event_id>/<place>", s)
	}
	place, err = strconv.Atoi(s[i+1:])
	if err != nil || place < 0 {
		return "", 0, fmt.Errorf("%q: the place is the name's position in the list, from 0", s)
	}
	return s[:i], place, nil
}

// AnalysisClients configures the portal's organisation sources
// (portal.client_sources.v1, contracts v1.13.0, owner D-102): every page an
// organisation lists, its own and those it watches, read by the ingest role
// in its own consumer group. Every record is stored and answered on
// analysis.client_sources_applied.v1; a set counts only while Apply is on.
type AnalysisClients struct {
	Enabled       bool   `koanf:"enabled"`
	ConsumerGroup string `koanf:"consumer_group"`
	// Apply: the sets count (copied into client_sources: the hot tier, the
	// comments always read, alerts, the faces scope, the stats). Off, the
	// portal's rows there are removed and the sets kept. Turned by the owner.
	Apply bool `koanf:"apply"`
}

// AnalysisDialect configures the local language and dialect detector at
// ingest (owner D-101, L2b; docs/master/location-plan.md section 4): each
// comment row of the comment network gets its text's label, never the
// text, and the audience mix's languages come from all of them.
type AnalysisDialect struct {
	// Enabled: the ingest role labels the rows (with
	// analysis.audience.enabled, whose rows they are).
	Enabled bool `koanf:"enabled"`
	// ModelID: the kept model (sb-analysis dialect models) the Arabic
	// dialects come from; 0: none, so languages by their letters only and
	// Arabic as "ar". A new model is chosen here, by a reviewed change.
	ModelID int64 `koanf:"model_id"`
	// MinConfidence: below it, Arabic is "ar" rather than a dialect.
	MinConfidence float64 `koanf:"min_confidence"`
	// MaxModelMiB: a bigger model isn't loaded (the pod's memory is sized
	// for this); the rows are then labelled without one.
	MaxModelMiB int `koanf:"max_model_mib"`
}

// AnalysisAudienceMix configures the audience mix (owner D-101, L5b):
// after each Iraq day, each account whose posts had comments in the
// window gets its commenters by country and language on
// analysis.audience_mix.v1, when it changed.
type AnalysisAudienceMix struct {
	// Enabled: the ingest role works the mixes out (with
	// analysis.audience.enabled, whose rows they come from).
	Enabled bool `koanf:"enabled"`
	// WindowDays: the window, in Iraq days before today; less than
	// keep_days, so the rows are all there.
	WindowDays int `koanf:"window_days"`
	// After: how long past midnight to wait, so the day's late comments
	// are in; Every: how often to check whether a run is due.
	After time.Duration `koanf:"after"`
	Every time.Duration `koanf:"every"`
	// Batch: accounts worked out in one transaction.
	Batch int `koanf:"batch"`
}

// Location publish settings.
const (
	LocationPublishAll    = "all"
	LocationPublishPublic = "public"
)

// AnalysisTopics configures the dynamic topic list: the model proposes
// topics missing from the list; they are deduplicated, kept as candidates
// and join the list once used by ApproveMinItems items and checked by the
// curation model (duplicates merged, names of people or companies
// rejected).
type AnalysisTopics struct {
	// Dynamic: false keeps the taxonomy file as a fixed list.
	Dynamic         bool          `koanf:"dynamic"`
	ApproveMinItems int           `koanf:"approve_min_items"`
	CurateEvery     time.Duration `koanf:"curate_every"`
	// SchemaIDs: where a text request's schema lists the topic IDs again,
	// besides the list itself: all, topics or none (prompt.TopicIDs).
	SchemaIDs string `koanf:"schema_ids"`
	// ShortNames lists the topics of a text request without the names that say
	// nothing more than the ID (taxonomy.ShortPrompt).
	ShortNames bool       `koanf:"short_names"`
	Rest       TopicsRest `koanf:"rest"`
	// Curation: provider and model of the daily check ("" provider =
	// approve candidates on the count alone).
	Curation Route `koanf:"curation"`
}

// TopicsRest takes the topics that few texts carry off the list, which every
// request pays for, until enough new texts propose them. Counted once a day.
type TopicsRest struct {
	// Apply: false only counts them (sb_analysis_topics).
	Apply bool `koanf:"apply"`
	// After is how long a topic must have been on the list, and the time
	// whose readings are counted.
	After time.Duration `koanf:"after"`
	// MinShare: a topic in fewer than this share of what was read rests.
	MinShare float64 `koanf:"min_share"`
}

// AnalysisEntities configures the automatic growth of the entity
// registry: names found at least MinSeen times are decided by the
// curation model (analysis.topics.curation) every CurateEvery.
type AnalysisEntities struct {
	Auto        bool          `koanf:"auto"`
	MinSeen     int           `koanf:"min_seen"`
	CurateEvery time.Duration `koanf:"curate_every"`
	// PublishNamed: each result carries the names of the registry that code
	// finds in the item's text (named_entities, contracts v1.21.0).
	PublishNamed bool `koanf:"publish_named"`
}

// AnalysisBots configures bot detection from behaviour.
type AnalysisBots struct {
	Enabled bool          `koanf:"enabled"`
	Every   time.Duration `koanf:"every"`
	// Window of activity scored; authors with fewer than MinItems items in
	// it are not scored.
	Window   time.Duration `koanf:"window"`
	MinItems int           `koanf:"min_items"`
	// Score thresholds of the levels (0-100).
	SuspectedScore int `koanf:"suspected_score"`
	LikelyScore    int `koanf:"likely_score"`
	// CoordinationAuthors: the same substantial text from this many
	// authors counts as coordinated.
	CoordinationAuthors int `koanf:"coordination_authors"`
}

// Grouping packs a thread's items into one request.
type Grouping struct {
	MaxItems int `koanf:"max_items"`
	// MaxChars caps the items' text per request (a proxy for input tokens).
	MaxChars int `koanf:"max_chars"`
	// ContextChars truncates the thread's post text sent as context.
	ContextChars int `koanf:"context_chars"`
	// PostShortChars: posts up to this length use the comment route (0:
	// none, every post the post route). When it goes down, those waiting
	// move along (Pipeline.PostsToTheirRoute).
	PostShortChars int `koanf:"post_short_chars"`
	// PackItems joins the comments of several posts of a platform in one
	// request of up to this many, each under its own post (0: a request holds
	// one post's). Most posts have fewer than five comments waiting, and every
	// request pays for the instructions once more.
	PackItems int `koanf:"pack_items"`
}

// MediaContext tells the text routes what the pictures and videos of a post
// show, as far as they were read before (owner, 2 January 2027: most posts
// rely on them for what they are about).
type MediaContext struct {
	// Comments: comments are read under their post's text and what it shows.
	// Posts: a post is read together with what it shows.
	Comments bool `koanf:"comments"`
	Posts    bool `koanf:"posts"`
	// CommentsSpeech: with Comments, only the comments under a video in which
	// at least so many letters are said (written down by us, or the platform's
	// captions) are read with what the post shows; all other requests stay as
	// they are without it (0: the comments under every post).
	CommentsSpeech int `koanf:"comments_speech"`
	// MaxChars is how many letters of it go along, of a post's pictures and
	// videos together: the speech is cut first (prompt.CapShown).
	MaxChars int `koanf:"max_chars"`
	// The rest says what happens to a post that isn't whole yet, and needs
	// Posts. Wait: a new one waits until each of its files has an end (read,
	// given up, skipped, deleted, or never stored), up to so long (0: it doesn't
	// wait). ClientWait: the same for the posts of hot and clients' accounts,
	// those of the set read in full, and those whose text names a client's
	// brand, whose files are read before all others (0: these don't wait).
	// FirstWait: one that names no file waits only this long for a first one to
	// be announced, and as long after the last. NamesFiles: the platforms whose
	// posts name all of their files, so that one that names none has none and
	// doesn't wait. Old posts never wait.
	Wait       time.Duration `koanf:"wait"`
	ClientWait time.Duration `koanf:"client_wait"`
	FirstWait  time.Duration `koanf:"first_wait"`
	NamesFiles []string      `koanf:"names_files"`
	// AgainDaily: one that was read without them is read once more when they
	// come and can change something, at most so many a day (0: none), while it
	// was read no longer than AgainWithin ago.
	AgainDaily  int           `koanf:"again_daily"`
	AgainWithin time.Duration `koanf:"again_within"`
	// WithoutText: a post without a word of its own, which is never read
	// otherwise, is read once its files were.
	WithoutText bool `koanf:"without_text"`
}

func (m MediaContext) validate() (errs []error) {
	if (m.Comments || m.Posts) && (m.MaxChars < 200 || m.MaxChars > 4000) {
		errs = append(errs, fmt.Errorf("analysis.media_context.max_chars %d must be from 200 to 4000", m.MaxChars))
	}
	if m.CommentsSpeech < 0 || m.Comments && m.CommentsSpeech > m.MaxChars/2 {
		errs = append(errs, fmt.Errorf("analysis.media_context.comments_speech %d must be from 0 to half of max_chars", m.CommentsSpeech))
	}
	if m.Wait < 0 || m.Wait > 48*time.Hour || m.ClientWait < 0 || m.ClientWait > m.Wait || m.AgainDaily < 0 {
		errs = append(errs, errors.New("analysis.media_context: wait must be from 0 to 48h, client_wait from 0 to wait and again_daily at least 0"))
	}
	for _, p := range m.NamesFiles {
		if !slices.Contains([]string{"facebook", "instagram", "tiktok", "youtube"}, p) {
			errs = append(errs, fmt.Errorf("analysis.media_context.names_files: %q is no platform", p))
		}
	}
	if m.Wait > 0 || m.AgainDaily > 0 || m.WithoutText {
		if !m.Posts {
			errs = append(errs, errors.New("analysis.media_context: wait, again_daily and without_text need posts"))
		}
		if m.FirstWait < time.Minute || m.FirstWait > 24*time.Hour || m.AgainWithin < time.Hour || m.AgainWithin > 30*24*time.Hour {
			errs = append(errs, errors.New("analysis.media_context: first_wait must be from 1m to 24h and again_within from 1h to 720h"))
		}
	}
	return errs
}

// AnalysisAnswers is the form of the text routes' answers.
type AnalysisAnswers struct {
	// SkipEmpty lets an answer leave out the fields with nothing to say: no
	// proposal, no emotion, no flag (prompt.Form).
	SkipEmpty bool `koanf:"skip_empty"`
}

// BatchLane submits provider batch jobs (50% off, results within 24h).
type BatchLane struct {
	SubmitEvery time.Duration `koanf:"submit_every"`
	PollEvery   time.Duration `koanf:"poll_every"`
	MaxRequests int           `koanf:"max_requests"`
	// MaxItems caps the items claimed per submission.
	MaxItems int `koanf:"max_items"`
	// TopUpItems: after claiming, a round also claims each claimed
	// thread's other waiting comments (up to grouping.max_items a thread),
	// at most this many in all (0 = off). A claim of the oldest items holds
	// one or two of most threads, so without it most requests carry one or
	// two comments and the cached prompt is read once for each.
	TopUpItems int `koanf:"top_up_items"`
	// CollectWorkers: a batch's results stored at once, each in its own
	// transaction (and database connection), when it is collected.
	CollectWorkers int `koanf:"collect_workers"`
	// MaxOpen: a round isn't sent while more than this many batches are
	// open (sent, not collected), so answers aren't paid for faster than
	// they are collected (0 = no limit).
	MaxOpen int `koanf:"max_open"`
	// RecentFirst: live items published within this long of now are
	// claimed before older ones, within each platform's share
	// (store.ClaimShared; 0 = off, oldest queued first).
	RecentFirst time.Duration `koanf:"recent_first"`
	// PostsFirst: on the comment route, new short posts are claimed and
	// sent before the comments waiting there (the owner's order: every
	// post first).
	PostsFirst bool `koanf:"posts_first"`
	// CommentsWait: a new comment read because it is among its post's top
	// ones or in the sample waits up to this long for others of its post, so
	// a request carries more of them (0: none waits). Comments of hot
	// accounts and those naming a brand go at once, and so does a post's
	// whole lot once it fills a request (grouping.max_items).
	CommentsWait time.Duration `koanf:"comments_wait"`
	// TitleWait: a new YouTube post that came with its title alone waits this
	// long for its description (0: it doesn't). Most get one some minutes
	// later, as an edit, and would be read and paid for twice. Posts of hot
	// accounts, those naming a client's brand, and old ones don't wait.
	TitleWait time.Duration `koanf:"title_wait"`
	// SubmitLease is how long claimed items stay leased while their
	// batch is built and sent: a process that dies or fails before sending
	// gives them back within it.
	SubmitLease time.Duration `koanf:"submit_lease"`
	// Lease is how long items stay claimed once their batch is sent
	// (longer than the provider's 24h window).
	Lease time.Duration `koanf:"lease"`
	// FallbackAfter: when the primary has been unavailable this long, batch
	// items go through the route's fallback in real time.
	FallbackAfter time.Duration `koanf:"fallback_after"`
}

// RealtimeLane calls providers synchronously.
type RealtimeLane struct {
	Workers int `koanf:"workers"`
	// Wait lets a thread's siblings accumulate before an item is claimed.
	Wait  time.Duration `koanf:"wait"`
	Lease time.Duration `koanf:"lease"`
	// Poll is the wait after an empty poll; while the lane stays empty it
	// doubles up to IdlePoll, and one worker polls for all of them.
	Poll     time.Duration `koanf:"poll"`
	IdlePoll time.Duration `koanf:"idle_poll"`
}

// Route configures one content type: which model, lane and fallback.
type Route struct {
	Provider string `koanf:"provider"`
	Model    string `koanf:"model"`
	// Lane: batch or realtime (urgent items always use realtime).
	Lane string `koanf:"lane"`
	// Effort: low | medium | high | "" (provider default). Thinking: off |
	// adaptive.
	Effort    string `koanf:"effort"`
	Thinking  string `koanf:"thinking"`
	MaxTokens int    `koanf:"max_tokens"`
	// Fallback provider and model for the real-time lane ("" = none).
	FallbackProvider string `koanf:"fallback_provider"`
	FallbackModel    string `koanf:"fallback_model"`
	// DailyUSD caps the route's spend per day (0 = only the global budget).
	DailyUSD float64 `koanf:"daily_usd"`
	// Escalation route: items mentioning a tracked entity whose calibrated
	// confidence is below MinConfidence (or sarcastic/mixed) are re-queued
	// on the "escalation" route.
	MinConfidence float64 `koanf:"min_confidence"`
	// SampleRate (audit route): share of analysed items re-analysed.
	SampleRate float64 `koanf:"sample_rate"`
	Enabled    *bool   `koanf:"enabled"`
}

// On reports whether the route is enabled (default true).
func (r Route) On() bool { return r.Enabled == nil || *r.Enabled }

// Urgent decides which items skip the batch lane.
type Urgent struct {
	// TrackedEntities: items whose text matches the alias of an entity some
	// client tracks.
	TrackedEntities bool `koanf:"tracked_entities"`
	// HotAccounts are hot-tier accounts by source id (e.g. "fb:page:123"):
	// their posts, and the comments on them, are analysed in real time.
	// The platform's account registry takes over with the contract.
	HotAccounts []string `koanf:"hot_accounts"`
	// Watchlists: the accounts clients monitor (sb-analysis sources
	// monitor) are hot too, re-read every Refresh.
	Watchlists bool          `koanf:"watchlists"`
	Refresh    time.Duration `koanf:"refresh"`
	// Sources always analysed in real time (older name; same as
	// hot_accounts).
	Sources []string `koanf:"sources"`
}

// Provider is an LLM provider account.
type Provider struct {
	// Kind: anthropic | openai_compat | fake.
	Kind    string `koanf:"kind"`
	BaseURL string `koanf:"base_url"`
	// BaseURLs (openai_compat): a pool of identical speech-to-text servers
	// (the chart's whisper replicas); each takes one transcription at a
	// time. Set analysis.media.video.stt_concurrency to their number.
	BaseURLs []string `koanf:"base_urls"`
	// APIKey: set through SB_ANALYSIS_ANALYSIS__PROVIDERS__<NAME>__API_KEY or a
	// secret config file, never in a committed file.
	APIKey     string        `koanf:"api_key"`
	Timeout    time.Duration `koanf:"timeout"`
	MaxRetries int           `koanf:"max_retries"`
	// RPS caps requests per second to the provider (0 = unlimited): across
	// every process sharing valkey, or per process without it.
	RPS float64 `koanf:"rps"`
	// Batch: whether the provider's batch API is used for the batch lane
	// (otherwise batch-lane items are sent in real time).
	Batch bool `koanf:"batch"`
	// TranscribeModel: speech-to-text model (openai_compat).
	TranscribeModel string `koanf:"transcribe_model"`
	// Server (openai_compat): "vllm" is a vLLM server of our own. Its answers
	// may leave out the fields the schema doesn't require
	// (analysis.answers.skip_empty), a route's thinking "off" goes with each
	// request, and what it reads costs nothing and waits for no budget. "": any
	// other API.
	Server string `koanf:"server"`
	// Concurrent is how many requests go to the provider at once, all routes
	// together, from each process (0 = no limit here). Without a batch API and
	// above 0, the batch lane's items are read all the time, so many requests
	// side by side, in place of one after another every batch.submit_every.
	Concurrent int `koanf:"concurrent"`
}

// maxConcurrent bounds Provider.Concurrent.
const maxConcurrent = 256

// ServerVLLM is Provider.Server of a vLLM server of our own.
const ServerVLLM = "vllm"

// Own reports whether the provider is a server of our own: its rent is paid,
// whatever it reads.
func (p Provider) Own() bool { return p.Server == ServerVLLM }

// ModelPrice is USD per million tokens, list price.
type ModelPrice struct {
	Input      float64 `koanf:"input"`
	Output     float64 `koanf:"output"`
	CacheRead  float64 `koanf:"cache_read"`
	CacheWrite float64 `koanf:"cache_write"`
	// BatchDiscount multiplies every price in the batch lane (0.5 = 50% off).
	BatchDiscount float64 `koanf:"batch_discount"`
	// PerMinute is the price of one audio minute (speech-to-text models).
	PerMinute float64 `koanf:"per_minute"`
}

// AnalysisHistory: old items a collector brings in (the master, 23 Dec
// 2026). A first read of an account carries weeks of its posts; without
// this they used up each day's budget before the day's new posts came.
type AnalysisHistory struct {
	// After: an item published longer than this before its collector saw it
	// is history, and so are a post's pictures and videos (by when they were
	// announced). An item its collector marks as a backfill always is; 0 =
	// only those. History is analysed behind everything else.
	After time.Duration `koanf:"after"`
	// BudgetShare: history is sent only while its route's spend today is
	// under this share of the route's cap (of the daily cap for a route
	// without its own), so the rest stays for live items, in (0, 1]
	// (1 = no reserve). It also waits whenever the comment sample does
	// (comments.sample_budget_share).
	BudgetShare float64 `koanf:"budget_share"`
	// NewestFirst changes the order history is read in: posts first, then
	// the comments of the sample, then the other comments, each the newest
	// published first, the platforms taking turns; all of it first for what
	// was published within FirstWithin of now, then for what is older (0: no
	// such first part). Off: the longest waiting first, whatever it is.
	// Either way it stays behind everything else and within BudgetShare.
	NewestFirst bool          `koanf:"newest_first"`
	FirstWithin time.Duration `koanf:"first_within"`
	// Line is money of its own for old text, beside the day's budget.
	Line HistoryLine `koanf:"line"`
}

// HistoryLine pays old posts and comments (text only) from money of their
// own, which counts against no cap of the budget: at most DailyUSD a day
// and TotalUSD in all, since the line was first used. While it is on, old
// text is paid from it alone and the day's budget is left to everything
// else. Once the total is spent it stops by itself, and old text goes on
// within history.budget_share as before; a higher total goes on where it
// stopped. On when both are above 0; needs newest_first, whose order it
// follows.
type HistoryLine struct {
	DailyUSD float64 `koanf:"daily_usd"`
	TotalUSD float64 `koanf:"total_usd"`
}

// On reports whether the line has money at all.
func (l HistoryLine) On() bool { return l.DailyUSD > 0 && l.TotalUSD > 0 }

// CommentsFull: every comment of a chosen set of accounts and posts is read
// (the set itself is in the database: "sb-analysis full-read").
type CommentsFull struct {
	// Enabled reads the set's new comments, with reason hot, through the
	// batch API like a post's most liked ones and from the day's budget.
	Enabled bool `koanf:"enabled"`
	// OwnPages: the pages that the portal's organisations list as their own
	// (analysis.client_sources, role own, whether or not its sets are applied)
	// belong to the set while they are listed. Not those they only watch.
	OwnPages bool `koanf:"own_pages"`
	// Resend sends the set's comments that were read as part of the sample
	// once more, with reason hot, when no other comment of their post waits to
	// be read any more: they stand for no others then. No AI call.
	Resend bool `koanf:"resend"`
	// Fetch looks in ClickHouse, once for each account and post of the set, for
	// the older comments that aren't here: set aside and gone there before the
	// key was added (pieces.drop), or from before this database. Line pays them,
	// after those that are here. Needs pieces.check, whose login, rows an hour
	// and turn it uses.
	Fetch bool `koanf:"fetch"`
	// Days: its older ones that nobody has read are read back to this many
	// days, the newest first, paid from Line alone.
	Days int `koanf:"days"`
	// Line is the money for those older ones, as analysis.history.line is
	// for old text: beside the day's budget, off unless both amounts are set.
	Line HistoryLine `koanf:"line"`
}

// AnalysisComments: which comments are analysed.
type AnalysisComments struct {
	// Full reads every comment of a chosen set.
	Full CommentsFull `koanf:"full"`
	// SampleShare is the share of comments analysed, in (0, 1] (1 = all).
	// A comment is in or out by its content ID alone, so the same one
	// always gets the same answer. A comment outside the share is counted
	// (analysis.comment_sample_daily) but not stored or analysed; its raw
	// text stays with the platform (ClickHouse, fbs's Postgres) for a
	// later analysis. Items that take the real-time lane (hot accounts,
	// tracked entities) are kept whatever the share, and a comment already
	// stored keeps getting its edits and deletions. Posts aren't sampled.
	// The owner's D-093 reads more before the sample (AlwaysTop,
	// AlwaysBrand, the hot tier); while the share is below 1 the sample is
	// queued behind them, at background priority.
	SampleShare float64 `koanf:"sample_share"`
	// AlwaysTop: each post's top comments by likes plus replies (replies
	// count as their post's comments) are always read, re-ranked as their
	// counts change, so one that climbs in later is read then; 0 = off.
	// A comment in none of the groups read is held (its text kept, unread)
	// so it can still be read if it climbs. TopMinScore: the least score
	// that counts ("loud": at least one like or reply).
	AlwaysTop   int   `koanf:"always_top"`
	TopMinScore int64 `koanf:"top_min_score"`
	// ShortHolds: a held comment's record is kept without its empty fields
	// and those its row has as columns, in about half the space, and one
	// sent again with nothing new isn't written again. Off, it is kept
	// whole. Both are read either way, by this version and later ones.
	ShortHolds bool `koanf:"short_holds"`
	// Pieces: the comments held unread in pieces that can go whole.
	Pieces CommentPieces `koanf:"pieces"`
	// Ranks: whose counts the ranking keeps.
	Ranks CommentRanks `koanf:"ranks"`
	// ReadLeaves: the comments that were read leave as well.
	ReadLeaves ReadLeaves `koanf:"read_leaves"`
	// ReadBack: older comments that a higher share takes in are read.
	ReadBack ReadBack `koanf:"read_back"`
	// OldWaiting: old comments leave the list of those that wait.
	OldWaiting OldWaiting `koanf:"old_waiting"`
	// AlwaysBrand: a comment that names a tracked registry entity (own
	// brand, competitor or watch list), or a keyword of the owner's list
	// tied to one (its group or spelling resolves to it) or one of its
	// published variants, is always read.
	AlwaysBrand bool `koanf:"always_brand"`
	// SampleBudgetShare: the sample (and history, which comes behind it)
	// is sent only while today's spend is under this share of
	// the daily cap, and the route's under this share of the route's cap,
	// so the rest is kept for the comments always read (1 = no reserve).
	SampleBudgetShare float64 `koanf:"sample_budget_share"`
	// SampleFirst turns that order round: the waiting comments of the sample,
	// the recent ones (batch.recent_first) of every platform, go first in each
	// batch round, with up to SampleBudgetShare of the money open then. The
	// top comments waiting with a score under TopLaterBelow (0: none) go
	// behind everything else new. Which comments are read stays the same.
	SampleFirst   bool  `koanf:"sample_first"`
	TopLaterBelow int64 `koanf:"top_later_below"`
	// MetricsTopic: read the comments' counts on content.metrics.v1 too
	// (with AlwaysTop); off, only the counts on the comment records rank.
	MetricsTopic bool `koanf:"metrics_topic"`
	// RankEvery: how often the posts whose comments' counts changed are
	// ranked again.
	RankEvery time.Duration `koanf:"rank_every"`
}

// ReadBack has older comments read after the share of comments read went up:
// those the sample takes in now and that were never read, from ClickHouse. It
// costs what reading them costs, within the day's budget.
type ReadBack struct {
	// Since is the day (2027-01-31) back to which they are looked for, by
	// when they were seen; "" is off. Once for each share and day.
	Since string `koanf:"since"`
	// Below: it goes on only while fewer comments than that wait for their
	// reading.
	Below int `koanf:"below"`
}

// Day is Since as a time.
func (r ReadBack) Day() (time.Time, error) { return time.Parse(time.DateOnly, r.Since) }

// OldWaiting takes old comments (analysis.history.after) off the list of those
// that wait for a reading, where nothing pays for them and they only keep it
// full: they are held unread again, as most comments are. Comments on the pages
// clients have and watch, those of the set read in full, and those that name a
// brand or a name of the portal's list stay.
type OldWaiting struct {
	// Check looks them up in the platform's ClickHouse, once a week, and only
	// counts them.
	Check bool `koanf:"check"`
	// SetAside: those that ClickHouse is proven to have go, in a pass a day.
	// While it is on, old comments that come are held at once, and old posts'
	// top comments wait, as with a full list.
	SetAside bool `koanf:"set_aside"`
	// Pause is between two steps of at most 5,000 comments.
	Pause time.Duration `koanf:"pause"`
	// RestFrom and RestUntil are the hours without it, each as the time since
	// the day's start (Iraq time).
	RestFrom  time.Duration `koanf:"rest_from"`
	RestUntil time.Duration `koanf:"rest_until"`
}

func (o OldWaiting) validate(a *Analysis) error {
	if !o.Check && !o.SetAside {
		return nil
	}
	if !o.Check || !a.Comments.Pieces.Check || !a.Comments.AlwaysBrand || !a.Names.Enabled {
		return errors.New("analysis.comments.old_waiting: check needs pieces.check (for ClickHouse), always_brand and analysis.tracked_names.enabled " +
			"(a comment that names what a client follows stays); set_aside needs check")
	}
	if o.Pause < 0 || o.Pause > time.Minute || o.RestFrom < 0 || o.RestUntil < o.RestFrom || o.RestUntil > 24*time.Hour {
		return fmt.Errorf("analysis.comments.old_waiting: pause %v must be from 0 to 1m, and rest_from %v to rest_until %v hours of one day", o.Pause, o.RestFrom, o.RestUntil)
	}
	if o.SetAside && (!a.Backpressure.HoldComments || a.Comments.ReadBack.Since != "") {
		return errors.New("analysis.comments.old_waiting.set_aside needs backpressure.hold_comments, and read_back.since empty (that puts such comments on the list)")
	}
	return nil
}

// ReadLeaves lets comments leave that were read, with their readings, once every
// AI route is done with them. pieces.keep and pieces.rows_per_hour count here
// too.
type ReadLeaves struct {
	// Check looks them up in the platform's ClickHouse, over and over, and
	// counts whether it has each and its reading. It stays on while Drop is, and
	// after: with it a comment that comes again is known to have been read, and
	// isn't paid for twice.
	Check bool `koanf:"check"`
	// Drop: one that ClickHouse is proven to have, with its reading, goes.
	Drop bool `koanf:"drop"`
}

// RankMin is the least score with which a comment keeps its counts (Ranks): a
// like or a reply. A higher TopMinScore says what is read, not what is kept:
// it can be lowered again, and the counts are there then.
func (c AnalysisComments) RankMin() int64 { return min(c.TopMinScore, 1) }

// CommentRanks says whose counts the ranking keeps. Only a post's top comments
// (AlwaysTop) are ever read for their place in it.
type CommentRanks struct {
	// Keep is how many comments of a post keep their counts, its best; the
	// others' go, and one without a like or reply (RankMin) gets none. They
	// come again with the comment's next observation. 0: every comment's stay.
	Keep int `koanf:"keep"`
	// Days: a post none of whose comments was counted for so many days leaves
	// the ranking, with Keep above 0; seen again, it is ranked anew (0: never).
	Days int `koanf:"days"`
}

// CommentPieces keeps the comments held unread in pieces of a few hours, so
// that what ClickHouse has can go here without rewriting a table.
type CommentPieces struct {
	// Enabled puts the table in pieces, once; it can't be undone by turning
	// this off, and a version from before it can't hold a comment then. Off,
	// a table in pieces stays so, and each piece is made when it is needed.
	Enabled bool `koanf:"enabled"`
	// Check looks each piece's comments up in the platform's ClickHouse once
	// its time is over, and counts what it has of them. It needs the login
	// (CLICKHOUSE_HOST, ... in the environment).
	Check bool `koanf:"check"`
	// Drop: a piece goes once ClickHouse is proven to have its comments,
	// looked up right before; those it doesn't have move to the newest piece.
	// One among its post's top ones later is fetched from there.
	Drop bool `koanf:"drop"`
	// OldList is the list from before the pieces, their first one.
	OldList OldHolds `koanf:"old_list"`
	// Keep is how long after its end a piece stays; with the keyword
	// discovery on, also until its day has been counted.
	Keep time.Duration `koanf:"keep"`
	// RowsPerHour is the most rows this may read in ClickHouse in an hour.
	RowsPerHour uint64 `koanf:"rows_per_hour"`
}

// OldHolds lets the comments held before the pieces go as well.
type OldHolds struct {
	// Check looks the whole list up in ClickHouse once and counts what it has
	// of it, in turns of a few minutes.
	Check bool `koanf:"check"`
	// Drop: it goes as a piece does, looked up right before, once a piece after
	// it has gone.
	Drop bool `koanf:"drop"`
}

const (
	// maxCommentWorkers bounds analysis.ingest.comment_workers.
	maxCommentWorkers = 16
	// connsBesideWorkers are the database connections left for the rest of the
	// process (requests, publishing, the jobs) beside the comments' workers.
	connsBesideWorkers = 4
)

// AnalysisIngest is how the input topics are read and stored.
type AnalysisIngest struct {
	// CommentsApart: comments and their counts have a reader of their own, in
	// the same consumer group, so a wave of them holds up no post, media
	// announcement or erasure.
	CommentsApart bool `koanf:"comments_apart"`
	// CommentWorkers is how many store comments at once, split by their posts.
	// Each holds a database connection. Above 1 it needs CommentsApart.
	CommentWorkers int `koanf:"comment_workers"`
}

// AnalysisBackpressure caps the analysis queue's depth.
type AnalysisBackpressure struct {
	// MaxQueue and ResumeQueue hold comments back; MaxQueuePosts and
	// ResumeQueuePosts, much higher, hold posts back too (a safety valve
	// against one collector's backfill; 0 = posts never wait).
	MaxQueue         int64         `koanf:"max_queue"`
	ResumeQueue      int64         `koanf:"resume_queue"`
	MaxQueuePosts    int64         `koanf:"max_queue_posts"`
	ResumeQueuePosts int64         `koanf:"resume_queue_posts"`
	CheckEvery       time.Duration `koanf:"check_every"`
	// HoldComments: comments never wait in Kafka. At MaxQueue those of the
	// sample that are history are held unread instead of queued, at
	// MaxQueuePosts all of the sample; comments always read (brand, hot,
	// urgent) are queued as ever (the master, 25 Dec 2026).
	HoldComments bool `koanf:"hold_comments"`
	// MaxWaitingPosts and ResumeWaitingPosts: posts wait in Kafka by the
	// number of posts that wait here, however many comments do (0 = by
	// MaxQueuePosts, which then holds back comments only). Needs HoldComments.
	MaxWaitingPosts    int64 `koanf:"max_waiting_posts"`
	ResumeWaitingPosts int64 `koanf:"resume_waiting_posts"`
	// HoldOldTop: from MaxQueue on, a comment that is history and would be
	// read only as one of its post's top ones stays held too; its post is
	// ranked again once there is room. Needs HoldComments.
	HoldOldTop bool `koanf:"hold_old_top"`
}

// AnalysisRateLimit shares the providers' rps limits through valkey.
type AnalysisRateLimit struct {
	// KeyPrefix names the Valkey keys (one per provider).
	KeyPrefix string `koanf:"key_prefix"`
	// FallbackDivisor: while Valkey is unreachable each process sends at
	// rps / fallback_divisor (set it to the number of processes).
	FallbackDivisor int `koanf:"fallback_divisor"`
}

// AnalysisBudget caps spend per day (in Timezone).
type AnalysisBudget struct {
	DailyUSD float64 `koanf:"daily_usd"` // 0 = unlimited
	// AllowUnlimited must be set for daily_usd 0 outside service.env dev:
	// no cap only by an explicit choice, never by a missing setting.
	AllowUnlimited bool `koanf:"allow_unlimited"`
	// UrgentExempt lets urgent real-time work continue over budget.
	UrgentExempt bool         `koanf:"urgent_exempt"`
	Spread       BudgetSpread `koanf:"spread"`
}

// BudgetSpread opens the day's caps hour by hour (the master, 25 Dec 2026).
// Without it the day's money was spent within half an hour after midnight,
// on what waited then, and what was published during the day waited for the
// next one, urgent items too.
type BudgetSpread struct {
	// Enabled: each hour of the budget day opens a 24th of the caps of the
	// comment, post, image, video and embed routes; what an hour leaves is
	// there for the next.
	Enabled bool `koanf:"enabled"`
	// LateFrom: from this long after the day's start, what live items left
	// over goes to the comment sample and to history (their shares of the
	// caps no longer hold them back), and a route may go on past its own cap
	// with what the other routes haven't used, inside daily_usd.
	LateFrom time.Duration `koanf:"late_from"`
	// UrgentShare: the part of the comment and post routes' open money that
	// only urgent items may use, in [0, 1), so one that comes in after the
	// hour's round needn't wait for the next hour.
	UrgentShare float64 `koanf:"urgent_share"`
}

// ChosenComments configures which pictures on comments are read (the owner's
// D-217): only those of a comment chosen for reading, one of its post's top
// comments or of the sample, say, which is a comment stored here. Any other is
// acknowledged SKIPPED with reason "policy:comment_not_chosen", so its
// collector deletes the file.
type ChosenComments struct {
	Enabled bool `koanf:"enabled"`
	// Platforms it holds for.
	Platforms []string `koanf:"platforms"`
	// Wait: how long after it arrived a picture waits for its comment to be
	// chosen: it may be announced before its comment, and a comment can climb
	// into the top ones later, when a skipped picture's file is gone. 0 = no
	// wait.
	Wait time.Duration `koanf:"wait"`
}

// AnalysisMedia configures image and video analysis.
type AnalysisMedia struct {
	Enabled bool `koanf:"enabled"`
	// Consumer is the name acks carry; it must match media.required_consumers.
	Consumer string `koanf:"consumer"`
	// Kinds analysed, of fbs's media (fb.media.ready.v1); other kinds are
	// acknowledged without analysis.
	Kinds []string `koanf:"kinds"`
	// ContractKinds: the contract's media (content.media.ready.v1)
	// analysed, as "type/role" pairs ("image/content", "video/attachment"),
	// or "platform:type/role" for one platform only ("youtube:image/
	// thumbnail"); other pairs are acknowledged as SKIPPED with reason
	// "policy:type/role".
	ContractKinds []string `koanf:"contract_kinds"`
	// MonitoredRoles: roles analysed only when the file's account (fbs's
	// own media included) is monitored, known here as the source of stored items (its posts are
	// collected; a commenter never is): the owner's D-061, profile pictures
	// and banners of monitored pages, accounts and channels only. Others
	// are acknowledged SKIPPED with reason "policy:not_monitored".
	MonitoredRoles []string `koanf:"monitored_roles"`
	// MonitoredWait: such a file of an account with no stored item yet
	// waits this long after it arrived, without counting a try, before it
	// is skipped: a followed account's own picture can be announced before
	// its first post is stored. 0 = no wait.
	MonitoredWait time.Duration `koanf:"monitored_wait"`
	// HistoryShare: old posts' and comments' files (history.after) are sent
	// until the image route's, or the video route's, spend reaches this share
	// of its cap. 0: they get no money at all. They wait until their collector
	// deletes them; their posts are read without them.
	HistoryShare float64 `koanf:"history_share"`
	// ListPictures: the small picture of an Instagram post that its account's
	// list shows (igs, ig.list_first.pictures) and the large one of its page
	// are read once, whichever comes first, and faces are looked for in the
	// large one alone (core.ListPicture). Off, they are two pictures, both
	// paid for.
	ListPictures bool `koanf:"list_pictures"`
	// ChosenComments: pictures on comments go to the AI only with a comment
	// chosen for reading.
	ChosenComments ChosenComments `koanf:"chosen_comments"`
	// ThumbnailMaxSide caps a thumbnail's longer side (0 = image_max_side):
	// a video's thumbnail needs less detail than a post's photo.
	ThumbnailMaxSide int `koanf:"thumbnail_max_side"`
	Workers          int `koanf:"workers"`
	// MaxBytes caps a video (streamed to a temporary file, never held in
	// memory); ImageMaxBytes and ImageMaxPixels cap an image (read into
	// memory and decoded). Larger files fail permanently and are acked.
	MaxBytes       int64 `koanf:"max_bytes"`
	ImageMaxBytes  int64 `koanf:"image_max_bytes"`
	ImageMaxPixels int   `koanf:"image_max_pixels"`
	// WorkerMemoryMiB is one worker's worst case (a decoded image at
	// image_max_pixels, or an ffmpeg run); workers are lowered at start to
	// fit the container's memory limit.
	WorkerMemoryMiB int `koanf:"worker_memory_mib"`
	ImageMaxSide    int `koanf:"image_max_side"`
	// HEIFConvert is libheif's heif-convert, which turns a HEIC or AVIF
	// image (TikTok's, since 13 Nov) into a JPEG before it is analysed; it
	// is in the media image (--target analysis-media). Not found, such
	// images wait for it (media.ErrNotReadYet). "" = never converted.
	HEIFConvert string `koanf:"heif_convert"`
	// Poll is the wait after an empty poll; while the queue stays empty it
	// doubles up to IdlePoll, and one worker polls for all of them.
	Poll     time.Duration `koanf:"poll"`
	IdlePoll time.Duration `koanf:"idle_poll"`
	Lease    time.Duration `koanf:"lease"`
	MaxTries int           `koanf:"max_tries"`
	// OwnerWait and OwnerMargin: a file whose post (or comment) isn't
	// stored yet waits for it in the queue, without counting a try, so the
	// post's text and captions go with it; it goes ahead without them
	// OwnerWait after it arrived or OwnerMargin before its deadline,
	// whichever is first. Storing the post wakes it. OwnerWait 0: no wait.
	OwnerWait   time.Duration `koanf:"owner_wait"`
	OwnerMargin time.Duration `koanf:"owner_margin"`
	// RecentFirst (the owner's D-060, newest items first; the master, 13
	// Nov): files announced within it are claimed first, newest first, and
	// the rest after them, nearest deadline first. 0: nearest deadline
	// first for all, as before. DeadlineShare of the claims (0 to 1) go
	// first to the files due within DeadlineWithin, nearest deadline first,
	// so a file in its last hours isn't starved while new files arrive
	// faster than the workers take them. All of this for the files of posts
	// and comments; the accounts' own pictures come after them (1 Jan 2027).
	RecentFirst time.Duration `koanf:"recent_first"`
	// PagesFirst: the profile pictures and banners of pages (accounts with a
	// stored item) are claimed before every other file, and so are the files
	// that a post waits for (MediaContext.ClientWait). Otherwise they stand in
	// one line with all commenters' pictures, after posts' files.
	PagesFirst bool `koanf:"pages_first"`
	// DeadlineOld: deadline_share's claims take old posts' files too
	// (history), not only new ones: while there is money for more than what
	// is new, theirs aren't left to expire.
	DeadlineOld    bool          `koanf:"deadline_old"`
	DeadlineShare  float64       `koanf:"deadline_share"`
	DeadlineWithin time.Duration `koanf:"deadline_within"`
	Batch          MediaBatch    `koanf:"batch"`
	Video          VideoConfig   `koanf:"video"`
	QR             QRConfig      `koanf:"qr"`
	// Screenshots and NewsCards: optional questions in every image and
	// video request (the owner's D-109): a customer's screenshot of a
	// problem, and a designed news or quote card. No request is added, but
	// each is a little longer, and the prompt's version changes.
	Screenshots Switch `koanf:"screenshots"`
	NewsCards   Switch `koanf:"news_cards"`
	// LogoTypes: each logo in an answer also says what it stands for (a
	// brand, an organization, a public person and so on).
	LogoTypes Switch `koanf:"logo_types"`
	// PerceiveOnly: every image and video request asks only what is written,
	// shown and said in the file, with its page's name and the platform's own
	// description, and not what it means: no mood, topics or advertising, and
	// no topic list (the owner's D-234). Its post's reading says that.
	PerceiveOnly bool `koanf:"perceive_only"`
	// NameMoods: with PerceiveOnly, each name found keeps the mood toward it.
	// The portal reads it until the posts' reading also names what only their
	// pictures show.
	NameMoods bool          `koanf:"name_moods"`
	Compare   CompareConfig `koanf:"compare"`
	// FacebookResults: the results of the files fbs announces on its own
	// topic (inputs fb and fb-media).
	FacebookResults FacebookResultsConfig `koanf:"facebook_results"`
}

// MediaBatch sends old posts' and comments' pictures through the provider's
// batch API, at half the price and with answers within 24 hours. New ones,
// accounts' own pictures and videos go in real time as ever. Batches already
// sent are collected whether it is enabled or not.
type MediaBatch struct {
	Enabled bool `koanf:"enabled"`
	// After: a picture whose post is at least this old goes there too, and
	// one without a post once it has waited this long. 0: only old posts'
	// (history.after).
	After time.Duration `koanf:"after"`
	// Videos: videos go there too, by the same rule as pictures. Their frames,
	// faces and speech are done here before.
	Videos bool `koanf:"videos"`
	// A batch is filled in a file on the scratch disk, and sent when it holds
	// MaxRequests pictures or MaxBytes, or MaxWait after its first one.
	MaxRequests int           `koanf:"max_requests"`
	MaxBytes    int64         `koanf:"max_bytes"`
	MaxWait     time.Duration `koanf:"max_wait"`
	// MaxOpen: while this many batches are sent and not collected, no
	// picture goes into another.
	MaxOpen int `koanf:"max_open"`
}

// MediaBatchSending is the most time sending a batch of pictures takes, its
// retries included. A request not sent batch.submit_lease after it was made
// is closed, so a batch must be filled and sent within it.
const MediaBatchSending = 9 * time.Minute

// FacebookResultsConfig: fbs's own files' results on analysis.media.v1,
// under the contract's IDs. Off, they stay in our database only. The owner's
// yes: decision 17 of docs/owner/analysis-decisions.md (25 Dec 2026).
type FacebookResultsConfig struct {
	// Publish: new results go out as they are made.
	Publish bool `koanf:"publish"`
	// PublishStored: those stored before go out once, StoredBatch a minute,
	// without any AI call. It needs Publish.
	PublishStored bool `koanf:"publish_stored"`
	StoredBatch   int  `koanf:"stored_batch"`
}

// Switch turns one optional part on.
type Switch struct {
	Enabled bool `koanf:"enabled"`
}

// CompareConfig: a second model, on a server of our own, reads a sample of
// the images after today's model has (the owner's D-108: models are compared
// with today's, not with people). Its answers are kept in a table of their
// own and change nothing.
type CompareConfig struct {
	Enabled bool `koanf:"enabled"`
	// Provider is an openai_compat provider of our own (plain http, no
	// key): never a paid service.
	Provider string `koanf:"provider"`
	Model    string `koanf:"model"`
	// Share of the images in the sample, 0 to 1.
	Share float64 `koanf:"share"`
	// MaxImages ends the test: at most MaxCompared, every model together.
	MaxImages int `koanf:"max_images"`
	// Timeout is how long a picture is held for the second model.
	Timeout time.Duration `koanf:"timeout"`
}

// MaxCompared is the most images a second model may read (the master, 22
// Dec).
const MaxCompared = 1000

// QRConfig: the QR codes in images and videos, read by a library here (the
// owner's D-109). No link in one is opened.
type QRConfig struct {
	Enabled bool `koanf:"enabled"`
	// FrameSide is the longer side a video's frames are read at (never
	// enlarged): at the size the model gets them, most codes are too small.
	FrameSide int `koanf:"frame_side"`
}

// VideoConfig: key frames with ffmpeg, speech-to-text through a provider.
type VideoConfig struct {
	Enabled     bool   `koanf:"enabled"`
	FFmpeg      string `koanf:"ffmpeg"`
	MaxFrames   int    `koanf:"max_frames"`
	FrameSide   int    `koanf:"frame_side"`
	MaxSeconds  int    `koanf:"max_seconds"`
	STTProvider string `koanf:"stt_provider"`
	STTLanguage string `koanf:"stt_language"`
	// STTMaxRepeats: a phrase a speech model writes more often than this in
	// a row is cut to this many, and one letter written over and over to
	// three (textnorm.CutLoops). 0 = transcripts stay as they come.
	STTMaxRepeats int `koanf:"stt_max_repeats"`
	// STTSplitSeconds: the sound goes to the speech model in pieces of at
	// most this length, cut in pauses (package speech), for models that take
	// no more: 34 for Cohere Transcribe 2.0. 0 = whole, as Whisper wants it.
	STTSplitSeconds int `koanf:"stt_split_seconds"`
	// SkipKurdish leaves the transcript of a probably Kurdish video without
	// captions empty (transcript_source "none"): no speech model here knows
	// Kurdish. Off, such videos are only counted.
	SkipKurdish bool `koanf:"skip_kurdish"`
	// Compare: a second speech model hears some of the videos too.
	Compare SpeechCompareConfig `koanf:"compare"`
	// WithCover: a post's cover is read in its video's own request, as one
	// more picture, and gets no request and no result of its own. It is read
	// alone when the video isn't read, or was before the cover came.
	WithCover bool `koanf:"with_cover"`
	// STTConcurrency: transcriptions at once per media process. A video
	// that needs one while all are busy waits up to STTWait, then goes
	// back to the queue for STTRetryAfter (without counting a try), so
	// images keep flowing and a slow speech-to-text server isn't flooded.
	STTConcurrency int `koanf:"stt_concurrency"`
	// STTAhead: videos made ready beside those (fetched, frames and faces
	// taken), each in a media worker of its own, so that the next one's sound
	// is there when a server is free. 0: a server waits meanwhile.
	STTAhead int `koanf:"stt_ahead"`
	// FramesOnlyWithin: a video that can't get a speech-to-text slot (all
	// busy, or no server reachable) when its deadline is this near is
	// analysed from its frames alone (transcript_source "none") rather than
	// expire (the master, 13 Nov: a video without sound is better than a
	// video lost). 0 = it waits for a slot whatever its deadline.
	FramesOnlyWithin time.Duration `koanf:"frames_only_within"`
	STTWait          time.Duration `koanf:"stt_wait"`
	STTRetryAfter    time.Duration `koanf:"stt_retry_after"`
	Timeout          time.Duration `koanf:"timeout"`
	TempDir          string        `koanf:"temp_dir"`
}

// SpeechCompareConfig: a second speech model, on a server of our own, hears
// some of the videos stt_provider's has transcribed, so that a person can
// compare both texts before a switch (the master, 22 December 2026). Off by
// default; it changes no result, and waits whenever videos wait.
type SpeechCompareConfig struct {
	Enabled bool `koanf:"enabled"`
	// Provider names it in analysis.providers (its transcribe_model).
	Provider string `koanf:"provider"`
	// SplitSeconds is stt_split_seconds for this model.
	SplitSeconds int `koanf:"split_seconds"`
	// Videos and StopAfter end the test, whichever comes first; the time
	// runs from the first video compared.
	Videos    int           `koanf:"videos"`
	StopAfter time.Duration `koanf:"stop_after"`
	// PerAccount: at most this many videos of an account, compared or
	// failed. More fill the test sooner where few accounts bring most of
	// the videos, and make it say less about all the others.
	PerAccount int `koanf:"per_account"`
	// Timeout is the most one video may take.
	Timeout time.Duration `koanf:"timeout"`
}

// AnalysisPast lets a post or comment that waits to be read for the first
// time take the reading the AI made of it before this database began
// (November 2026), when nothing about it has changed: the same ID, the same
// input hash, today's version of the questions and a model in use today. It
// costs nothing, and it isn't published again: the platform has it. "sb-analysis
// past-readings copy" brings those readings here first.
type AnalysisPast struct {
	// Enabled counts what the readings held would save, every SweepEvery,
	// over all that waits (sb_analysis_past_readings_waiting).
	Enabled bool `koanf:"enabled"`
	// Apply takes them: right after an item comes in, and on each sweep.
	Apply      bool          `koanf:"apply"`
	SweepEvery time.Duration `koanf:"sweep_every"`
}

// AnalysisPrivacy controls what leaves the service and what is stored.
type AnalysisPrivacy struct {
	// MaskPII replaces phone numbers and e-mail addresses before text is
	// sent to a provider.
	MaskPII bool `koanf:"mask_pii"`
	// MaskTaggedUsers replaces the names of tagged accounts with "@user"
	// before text is sent to a provider; tagged entities of the registry
	// (brands, public figures) stay. The stored text is unchanged.
	MaskTaggedUsers bool `koanf:"mask_tagged_users"`
}

// Erasure modes (analysis.erasure.mode).
const (
	// ErasureApply deletes the subject's analysis data.
	ErasureApply = "apply"
	// ErasureRecord stores the request and deletes nothing.
	ErasureRecord = "record"
	// ErasureOff ignores the request (it is only counted and logged).
	ErasureOff = "off"
)

// AnalysisErasure decides what an erasure event does to analysis data.
// The owner keeps all data (no deletion): "record" stores the request and
// deletes nothing, so data is deleted only after the owner switches to
// "apply".
type AnalysisErasure struct {
	Mode string `koanf:"mode"`
	// Lifecycle reads lifecycle.erasure.v1 (contracts v1.8.0, the owner's
	// D-098: an account's personal data goes, its content stays under a
	// replacement ID), in its own consumer group, ConsumerGroup.
	Lifecycle     bool   `koanf:"lifecycle"`
	ConsumerGroup string `koanf:"consumer_group"`
	// WithdrawnMedia, with Lifecycle, also reads content.media.v1 in its own
	// consumer group, WithdrawnGroup, for the records without a value only: a
	// collector withdraws the cover of an erased person's sound that way,
	// when it never told us the maker.
	WithdrawnMedia bool   `koanf:"withdrawn_media"`
	WithdrawnGroup string `koanf:"withdrawn_group"`
	// HashKey keys the hash an erased account is remembered by, so its
	// later content gets the same replacement: hex, at least 32 bytes (the
	// platform's is 64 hex characters, derived from its seed), secret (the
	// chart reads it from platform-credentials), and kept for good. Never
	// logged. Without it, erasures are kept, not applied (counted in
	// sb_analysis_erasures_pending), and nothing is looked up.
	HashKey string `koanf:"hash_key"`
}

// Key is HashKey decoded from hex: nil when unset or invalid (Validate
// refuses an invalid one).
func (e AnalysisErasure) Key() []byte {
	k, err := hex.DecodeString(strings.TrimSpace(e.HashKey))
	if err != nil || len(k) < 32 {
		return nil
	}
	return k
}

// Rollups recomputes the daily rollups of days marked dirty.
type Rollups struct {
	Every time.Duration `koanf:"every"`
}

// AnalysisLimits bounds retries and work sizes.
type AnalysisLimits struct {
	MaxAttempts int `koanf:"max_attempts"`
	// CandidateMinSeen: unknown names seen this often appear in the review.
	CandidateMinSeen int `koanf:"candidate_min_seen"`
}

// RouteNames are the routes the service knows.
var RouteNames = []string{"comment", "post", "image", "video", "escalation", "audit"}

// Validate rejects analysis configs that would misbehave at runtime.
func (a *Analysis) Validate() error {
	var errs []error
	if a.Erasure.HashKey != "" && a.Erasure.Key() == nil {
		// Never the value itself.
		errs = append(errs, errors.New("analysis.erasure.hash_key must be hex, at least 32 bytes (64 hex characters)"))
	}
	if a.Erasure.Lifecycle && a.Erasure.ConsumerGroup == "" {
		errs = append(errs, errors.New("analysis.erasure.consumer_group is required with analysis.erasure.lifecycle"))
	}
	if a.Erasure.Lifecycle && a.Erasure.WithdrawnMedia && a.Erasure.WithdrawnGroup == "" {
		errs = append(errs, errors.New("analysis.erasure.withdrawn_group is required with analysis.erasure.withdrawn_media"))
	}
	switch a.Erasure.Mode {
	case ErasureApply, ErasureRecord, ErasureOff:
	default:
		errs = append(errs, fmt.Errorf("analysis.erasure.mode %q must be apply, record or off", a.Erasure.Mode))
	}
	seenInput := map[string]bool{}
	for _, in := range a.Inputs {
		if in != "fb" && in != "content" && in != "fb-media" {
			errs = append(errs, fmt.Errorf("analysis.inputs: %q must be fb, fb-media or content", in))
		}
		seenInput[in] = true
	}
	if seenInput["fb"] && seenInput["fb-media"] {
		errs = append(errs, errors.New("analysis.inputs: fb already reads fbs's media and erasures; use fb or fb-media, not both"))
	}
	for _, k := range a.Media.ContractKinds {
		if !ValidContractKind(k) {
			errs = append(errs, fmt.Errorf("analysis.media.contract_kinds: %q must be type/role, from the contract's media types and roles", k))
		}
	}
	for name, r := range a.Routes {
		known := false
		for _, n := range RouteNames {
			known = known || n == name
		}
		if !known {
			errs = append(errs, fmt.Errorf("analysis.routes.%s: unknown route (want one of %v)", name, RouteNames))
			continue
		}
		if !r.On() {
			continue
		}
		if _, ok := a.Providers[r.Provider]; !ok {
			errs = append(errs, fmt.Errorf("analysis.routes.%s.provider %q is not in analysis.providers", name, r.Provider))
		}
		if r.Model == "" {
			errs = append(errs, fmt.Errorf("analysis.routes.%s.model is empty", name))
		}
		if r.Lane != "batch" && r.Lane != "realtime" {
			errs = append(errs, fmt.Errorf("analysis.routes.%s.lane %q must be batch or realtime", name, r.Lane))
		}
		if r.FallbackProvider != "" {
			if _, ok := a.Providers[r.FallbackProvider]; !ok {
				errs = append(errs, fmt.Errorf("analysis.routes.%s.fallback_provider %q is not in analysis.providers", name, r.FallbackProvider))
			}
			if r.FallbackModel == "" {
				errs = append(errs, fmt.Errorf("analysis.routes.%s.fallback_model is empty", name))
			}
		}
		switch r.Thinking {
		case "", "off", "adaptive":
		default:
			errs = append(errs, fmt.Errorf("analysis.routes.%s.thinking %q must be off or adaptive", name, r.Thinking))
		}
		if r.SampleRate < 0 || r.SampleRate > 1 {
			errs = append(errs, fmt.Errorf("analysis.routes.%s.sample_rate must be in [0, 1]", name))
		}
	}
	for name, p := range a.Providers {
		switch p.Kind {
		case "anthropic", "openai_compat", "fake":
		default:
			errs = append(errs, fmt.Errorf("analysis.providers.%s.kind %q must be anthropic, openai_compat or fake", name, p.Kind))
		}
		if p.Kind == "openai_compat" && p.BaseURL == "" && len(p.BaseURLs) == 0 {
			errs = append(errs, fmt.Errorf("analysis.providers.%s.base_url is required for openai_compat", name))
		}
		if p.Server != "" && (p.Server != ServerVLLM || p.Kind != "openai_compat") {
			errs = append(errs, fmt.Errorf("analysis.providers.%s.server %q must be empty, or %q with the kind openai_compat", name, p.Server, ServerVLLM))
		}
		if p.Concurrent < 0 || p.Concurrent > maxConcurrent {
			errs = append(errs, fmt.Errorf("analysis.providers.%s.concurrent %d must be between 0 and %d", name, p.Concurrent, maxConcurrent))
		}
	}
	if a.Comments.SampleShare <= 0 || a.Comments.SampleShare > 1 {
		errs = append(errs, fmt.Errorf("analysis.comments.sample_share %v must be above 0 and at most 1", a.Comments.SampleShare))
	}
	if a.Comments.AlwaysTop < 0 || a.Comments.TopMinScore < 0 {
		errs = append(errs, errors.New("analysis.comments.always_top and top_min_score must be >= 0"))
	}
	if a.Comments.TopLaterBelow < 0 {
		errs = append(errs, errors.New("analysis.comments.top_later_below must be >= 0"))
	}
	if a.Comments.SampleBudgetShare <= 0 || a.Comments.SampleBudgetShare > 1 {
		errs = append(errs, fmt.Errorf("analysis.comments.sample_budget_share %v must be above 0 and at most 1", a.Comments.SampleBudgetShare))
	}
	if h := a.History; h.After < 0 || h.FirstWithin < 0 || h.BudgetShare <= 0 || h.BudgetShare > 1 {
		errs = append(errs, fmt.Errorf("analysis.history: after %v and first_within %v must be >= 0 and budget_share %v above 0 and at most 1",
			h.After, h.FirstWithin, h.BudgetShare))
	}
	if l := a.History.Line; l.DailyUSD < 0 || l.TotalUSD < 0 {
		errs = append(errs, fmt.Errorf("analysis.history.line: daily_usd %v and total_usd %v must be >= 0", l.DailyUSD, l.TotalUSD))
	} else if l.On() && !a.History.NewestFirst {
		errs = append(errs, errors.New("analysis.history.line needs analysis.history.newest_first: it pays old text in that order"))
	}
	if f := a.Comments.Full; f.Days < 1 || f.Line.DailyUSD < 0 || f.Line.TotalUSD < 0 {
		errs = append(errs, fmt.Errorf("analysis.comments.full: days %d must be at least 1, line.daily_usd %v and line.total_usd %v >= 0",
			f.Days, f.Line.DailyUSD, f.Line.TotalUSD))
	} else if f.Line.On() && (!f.Enabled || !a.History.NewestFirst) {
		errs = append(errs, errors.New("analysis.comments.full.line needs comments.full.enabled and history.newest_first"))
	} else if f.OwnPages && (!f.Enabled || !a.Clients.Enabled) {
		errs = append(errs, errors.New("analysis.comments.full.own_pages needs comments.full.enabled and client_sources.enabled"))
	} else if f.Resend && !f.Enabled {
		errs = append(errs, errors.New("analysis.comments.full.resend needs comments.full.enabled"))
	} else if f.Fetch && (!f.Enabled || !a.Comments.Pieces.Check) {
		errs = append(errs, errors.New("analysis.comments.full.fetch needs comments.full.enabled and comments.pieces.check"))
	}
	if p := a.Past; p.Apply && !p.Enabled || p.Enabled && p.SweepEvery <= 0 {
		errs = append(errs, errors.New("analysis.past_readings needs enabled for apply, and a sweep_every above 0 when enabled"))
	}
	if s := a.Media.HistoryShare; s < 0 || s > 1 {
		errs = append(errs, fmt.Errorf("analysis.media.history_share %v must be from 0 to 1", s))
	}
	if a.Media.MonitoredWait < 0 {
		errs = append(errs, errors.New("analysis.media.monitored_wait must be >= 0"))
	}
	if c := a.Media.ChosenComments; c.Wait < 0 {
		errs = append(errs, errors.New("analysis.media.chosen_comments.wait must be >= 0"))
	} else if c.Enabled && len(c.Platforms) == 0 {
		errs = append(errs, errors.New("analysis.media.chosen_comments.platforms must name a platform when it is enabled"))
	}
	if a.Comments.AlwaysTop > 0 && a.Comments.RankEvery <= 0 {
		errs = append(errs, errors.New("analysis.comments.rank_every must be > 0 when always_top is set"))
	}
	if r := a.Comments.Ranks; r.Keep < 0 || r.Keep > 0 && (a.Comments.AlwaysTop <= 0 || r.Keep < a.Comments.AlwaysTop) || r.Days < 0 || r.Days > 0 && r.Days < 7 {
		errs = append(errs, fmt.Errorf("analysis.comments.ranks: keep %d must be 0 (every comment) or at least always_top (%d), and days %d must be 0 (never) or at least 7",
			r.Keep, a.Comments.AlwaysTop, r.Days))
	}
	if a.Comments.Pieces.Enabled && (a.Comments.AlwaysTop <= 0 || !a.Comments.ShortHolds) {
		errs = append(errs, errors.New("analysis.comments.pieces needs analysis.comments.always_top above 0 (without it no comment is held) "+
			"and short_holds (without it a comment sent again with nothing new moves to the newest piece)"))
	}
	if p := a.Comments.Pieces; p.Check && !p.Enabled || p.Drop && !p.Check || p.Check && (p.Keep < time.Hour || p.RowsPerHour < 1_000_000) {
		errs = append(errs, errors.New("analysis.comments.pieces: check needs enabled, a keep of at least 1h and rows_per_hour of at least 1000000; drop needs check"))
	}
	if p := a.Comments.Pieces; p.OldList.Check && !p.Check || p.OldList.Drop && (!p.OldList.Check || !p.Drop) {
		errs = append(errs, errors.New("analysis.comments.pieces.old_list: check needs pieces.check; drop needs its own check and pieces.drop"))
	}
	if r := a.Comments.ReadLeaves; r.Check && !a.Comments.Pieces.Check || r.Drop && (!r.Check || !a.Comments.Pieces.Drop || !a.Audience.Enabled) {
		errs = append(errs, errors.New("analysis.comments.read_leaves: check needs pieces.check; drop needs check, pieces.drop and analysis.audience.enabled "+
			"(what is still needed of a comment that has left is kept there)"))
	}
	if r := a.Comments.ReadBack; r.Since != "" {
		if _, err := r.Day(); err != nil || !a.Comments.Pieces.Check || r.Below <= 0 || int64(r.Below) >= a.Backpressure.MaxQueue {
			errs = append(errs, fmt.Errorf("analysis.comments.read_back: since must be a day such as 2027-01-31 (it is %q), below above 0 and below backpressure.max_queue, and it needs pieces.check",
				r.Since))
		}
	}
	if err := a.Comments.OldWaiting.validate(a); err != nil {
		errs = append(errs, err)
	}
	if a.Grouping.MaxItems <= 0 || a.Grouping.MaxChars <= 0 {
		errs = append(errs, errors.New("analysis.grouping.max_items and max_chars must be > 0"))
	}
	if n := a.Grouping.PackItems; n != 0 && (n < 2 || n > a.Grouping.MaxItems) {
		errs = append(errs, fmt.Errorf("analysis.grouping.pack_items %d must be 0, or from 2 to max_items (%d)", n, a.Grouping.MaxItems))
	}
	errs = append(errs, a.MediaContext.validate()...)
	if a.Answers.SkipEmpty {
		// Their strict schemas want every field answered; a vLLM server's don't.
		for _, name := range []string{"comment", "post", "escalation", "audit"} {
			for _, prov := range []string{a.Routes[name].Provider, a.Routes[name].FallbackProvider} {
				if pr := a.Providers[prov]; pr.Kind == "openai_compat" && !pr.Own() {
					errs = append(errs, fmt.Errorf("analysis.answers.skip_empty doesn't work with the provider %q of the route %s (openai_compat, unless its server is %q)",
						prov, name, ServerVLLM))
				}
			}
		}
	}
	if a.Urgent.Watchlists && a.Urgent.Refresh <= 0 {
		errs = append(errs, errors.New("analysis.urgent.refresh must be > 0 with watchlists"))
	}
	if in := a.Ingest; in.CommentWorkers < 1 || in.CommentWorkers > maxCommentWorkers || in.CommentWorkers > 1 && !in.CommentsApart {
		errs = append(errs, fmt.Errorf("analysis.ingest.comment_workers must be between 1 and %d, and above 1 needs comments_apart", maxCommentWorkers))
	} else if in.CommentWorkers > 1 && a.Postgres.MaxConns > 0 && in.CommentWorkers+connsBesideWorkers > int(a.Postgres.MaxConns) {
		errs = append(errs, fmt.Errorf("analysis.ingest.comment_workers: %d of them need analysis.postgres.max_conns of %d or more (it is %d), as the rest of the process needs connections too",
			in.CommentWorkers, in.CommentWorkers+connsBesideWorkers, a.Postgres.MaxConns))
	}
	if b := a.Backpressure; b.MaxQueue <= 0 || b.ResumeQueue < 0 || b.ResumeQueue >= b.MaxQueue || b.CheckEvery <= 0 {
		errs = append(errs, errors.New("analysis.backpressure: max_queue must be > 0, resume_queue between 0 and below it, check_every > 0"))
	}
	if b := a.Backpressure; b.MaxQueuePosts < 0 || b.MaxQueuePosts > 0 && (b.MaxQueuePosts <= b.MaxQueue || b.ResumeQueuePosts < 0 ||
		b.ResumeQueuePosts >= b.MaxQueuePosts) {
		errs = append(errs, errors.New("analysis.backpressure: max_queue_posts must be 0 (off) or above max_queue, resume_queue_posts between 0 and below it"))
	}
	if a.Backpressure.HoldComments && a.Comments.AlwaysTop <= 0 {
		errs = append(errs, errors.New("analysis.backpressure.hold_comments needs analysis.comments.always_top above 0 (without it no comment is held)"))
	}
	if b := a.Backpressure; b.MaxWaitingPosts < 0 || b.MaxWaitingPosts > 0 && (!b.HoldComments || b.MaxQueuePosts <= 0 ||
		b.ResumeWaitingPosts < 0 || b.ResumeWaitingPosts >= b.MaxWaitingPosts) {
		errs = append(errs, errors.New("analysis.backpressure: max_waiting_posts must be 0 (off) or above resume_waiting_posts, and needs hold_comments and max_queue_posts"))
	}
	if a.Backpressure.HoldOldTop && !a.Backpressure.HoldComments {
		errs = append(errs, errors.New("analysis.backpressure.hold_old_top needs hold_comments"))
	}
	if a.Budget.DailyUSD < 0 {
		errs = append(errs, errors.New("analysis.budget.daily_usd must be >= 0"))
	}
	if sp := a.Budget.Spread; sp.LateFrom < 0 || sp.LateFrom > 24*time.Hour || sp.UrgentShare < 0 || sp.UrgentShare >= 1 {
		errs = append(errs, fmt.Errorf("analysis.budget.spread: late_from %v must be between 0 and 24h and urgent_share %v in [0, 1)", sp.LateFrom, sp.UrgentShare))
	}
	if a.Media.Enabled && a.Media.Consumer == "" {
		errs = append(errs, errors.New("analysis.media.consumer is required when media is enabled"))
	}
	if a.Media.Enabled && (a.Media.MaxBytes <= 0 || a.Media.ImageMaxBytes <= 0 || a.Media.ImageMaxPixels <= 0 || a.Media.WorkerMemoryMiB <= 0) {
		errs = append(errs, errors.New("analysis.media.max_bytes, image_max_bytes, image_max_pixels and worker_memory_mib must be > 0"))
	}
	if e := a.Embed; e.Enabled && ((e.Provider == "" && e.URL == "") || e.Model == "" || e.Dims <= 0 || e.Dims > 4000 || e.Batch <= 0 || e.Lease <= 0 || e.Timeout <= 0) {
		errs = append(errs, errors.New("analysis.embed needs a url (or a provider), model, dims (1 to 4000, pgvector's halfvec index limit), batch, lease and timeout when enabled"))
	}
	if e := a.Embed; e.Enabled && e.Provider != "" {
		if p, ok := a.Providers[e.Provider]; !ok || p.Kind != "openai_compat" {
			errs = append(errs, fmt.Errorf("analysis.embed.provider %q must name an openai_compat provider in analysis.providers", e.Provider))
		}
		if e.DailyUSD < 0 {
			errs = append(errs, fmt.Errorf("analysis.embed.daily_usd %v must be >= 0", e.DailyUSD))
		}
	}
	if v := a.Vectors; v.Enabled {
		if p, ok := a.Providers[v.Provider]; !ok || p.Kind != "openai_compat" {
			errs = append(errs, fmt.Errorf("analysis.vectors.provider %q must name an openai_compat provider in analysis.providers", v.Provider))
		}
		if a.Pricing[v.Model].Input <= 0 {
			errs = append(errs, fmt.Errorf("analysis.vectors.model %q needs a price in analysis.pricing, or its daily_usd wouldn't hold", v.Model))
		}
		if v.Name == "" || v.Dims < 1 || v.CommentDims < 1 || v.Every < time.Minute || v.Batch < 1 || v.AtOnce < 1 || v.Timeout <= 0 || v.DailyUSD <= 0 || v.RowsPerHour == 0 ||
			!v.Posts && !v.Media && !v.Comments {
			errs = append(errs, errors.New("analysis.vectors needs name, dims, comment_dims, batch, at_once, timeout, daily_usd and rows_per_hour above 0, every of a minute or more, and posts, media or comments, when enabled"))
		}
	}
	if f := a.Faces; f.Enabled && (f.URL == "" || f.Timeout <= 0 || f.MinFacePx < 1 || f.MinFacePx > 10000 ||
		f.MinScore < 0 || f.MinScore > 1 || f.MaxYaw < 0 || f.MaxYaw > 10 || f.MinSharpness < 0 || f.MaxFaces < 1 ||
		f.MaxFaces > 1000 || f.DetectMaxSide < 160 || f.DetectMaxSide > 4096 || f.CropQuality < 10 || f.CropQuality > 100 ||
		f.RetryAfter <= 0 || f.FrameSide < 160 || f.FrameSide > 4096 || f.VideoSame <= 0 || f.VideoSame > 1 || f.AvatarDailyCap < 0) {
		errs = append(errs, errors.New("analysis.faces needs url, timeout > 0, min_face_px 1 to 10000, min_score 0 to 1, max_yaw 0 to 10, min_sharpness >= 0, max_faces 1 to 1000, detect_max_side 160 to 4096, crop_quality 10 to 100, retry_after > 0, frame_side 160 to 4096, video_same above 0 up to 1 and avatar_daily_cap >= 0 when enabled"))
	}
	if af := a.Faces.AvatarFirst; a.Faces.Enabled && (af.Enabled && (af.Comments < 1 || af.Pages < 1) || af.Apply && !af.Enabled) {
		errs = append(errs, errors.New("analysis.faces.avatar_first needs comments and pages of at least 1 when enabled, and enabled for apply"))
	}
	if fa := a.Faces.Actions; a.Faces.Enabled && fa.Enabled && fa.ConsumerGroup == "" {
		errs = append(errs, errors.New("analysis.faces.actions needs consumer_group when enabled"))
	}
	if m := a.Faces.Match; a.Faces.Enabled && (m.Possible <= 0 || m.Possible > m.Link || m.Link > 1 || m.Join <= 0 || m.Join > 1 ||
		m.JoinOne < m.Join || m.JoinOne > 1 || m.JoinMean < 0 || m.JoinMean > 1 || m.JoinRise < 0 || m.JoinRise > 0.5 ||
		m.Regroup < 0 || m.RegroupBack < 0 || m.Clean < 0 || m.CleanBack < 0 || m.RegroupBatch < 1 || m.RegroupBatch > 10000 || m.Merge <= 0 || m.Merge > 1 ||
		m.Neighbours < 1 || m.Neighbours > 100 || m.SingleDays < 1 || m.Batch < 1 || m.Batch > 10000 || m.Every <= 0 || m.ProposeEvery <= 0) {
		errs = append(errs, errors.New("analysis.faces.match needs 0 < possible <= link <= 1, join and merge above 0 up to 1, join_one from join up to 1, join_mean 0 to 1, join_rise 0 to 0.5, regroup, regroup_back, clean and clean_back >= 0, regroup_batch 1 to 10000, neighbours 1 to 100, single_days >= 1, batch 1 to 10000, every > 0 and propose_every > 0 when faces are enabled"))
	}
	if k := a.Keywords; k.File != "" {
		if _, ok := a.Providers[k.Route.Provider]; !ok {
			errs = append(errs, fmt.Errorf("analysis.keywords.route.provider %q is not in analysis.providers", k.Route.Provider))
		}
		if k.Route.Model == "" || k.Route.MaxTokens <= 0 || k.PerRequest <= 0 || k.MaxVariants <= 0 || k.Every <= 0 {
			errs = append(errs, errors.New("analysis.keywords needs route.model, route.max_tokens, per_request, max_variants and every when file is set"))
		}
	}
	if d := a.Keywords.Discover; d.Enabled && (a.Keywords.File == "" || d.Every <= 0 || d.Settle < 0 || d.BackfillDays < 0 ||
		d.MinItems <= 0 || d.MinAuthors <= 0 || d.MinSources <= 0 || d.MinLift <= 0 || d.RisingFactor <= 1 || d.RisingMinItems <= 0 ||
		d.MinEntityItems <= 0 || d.MaxWords < 1 || d.MaxWords > 5 || d.MinDailyItems < 1 || d.MaxDailyTerms <= 0 ||
		d.MaxCandidates <= 0 || d.MaxDailyTotals < d.MaxDailyTerms || d.MaxTermsInMemory < 1000) {
		errs = append(errs, errors.New("analysis.keywords.discover needs keywords.file, every > 0, settle and backfill_days >= 0, the min_* > 0, rising_factor > 1, max_words 1 to 5, min_daily_items >= 1, max_daily_terms and max_candidates > 0, max_daily_totals >= max_daily_terms and max_terms_in_memory >= 1000 when enabled"))
	}
	if d := a.Keywords.Discover; d.Enabled && (d.PerRequest < 1 || d.PerRequest > 50 || d.MaxRequests < 1 || d.Snippets < 0 || d.Snippets > 5 ||
		d.SnippetRunes < 50 || d.SnippetRunes > 500 || d.SnippetDays < 1 || d.SnippetDays > 7 || d.MinRelevance <= 0 || d.MinRelevance > 1 ||
		d.AskAgainAfter <= 0 || d.RecheckAfter <= 0 || d.EvidenceFactor <= 1 || d.ExpireAfter <= 0 || d.MaxPerGroup < 0 || d.MaxActive < 0) {
		errs = append(errs, errors.New("analysis.keywords.discover needs per_request 1 to 50, max_requests >= 1, snippets 0 to 5, snippet_runes 50 to 500, snippet_days 1 to 7, 0 < min_relevance <= 1, ask_again_after, recheck_after and expire_after > 0, evidence_factor > 1, max_per_group and max_active >= 0 (0: no cap) when enabled"))
	}
	if d := a.Keywords.Discover; (d.Everyday.Enabled && (!d.Enabled || d.Everyday.Days < 7 || d.Everyday.Days > 60 || d.Everyday.Times <= 1 ||
		d.Everyday.MinPosts < 1 || d.Everyday.MinAccounts < 1)) || (d.Everyday.Apply && !d.Everyday.Enabled) {
		errs = append(errs, errors.New("analysis.keywords.discover.everyday needs discover.enabled, days 7 to 60, times > 1, min_posts and min_accounts >= 1 when enabled, and enabled when apply is on"))
	}
	if d := a.Keywords.Discover; d.Actions.Enabled && (d.Actions.ConsumerGroup == "" || d.ExpireAfter <= 0 || d.AskAgainAfter <= 0 ||
		d.MaxPerGroup < 0 || d.MaxActive < 0) {
		errs = append(errs, errors.New("analysis.keywords.discover.actions needs consumer_group, expire_after and ask_again_after > 0, and max_per_group and max_active >= 0 when enabled"))
	}
	if c := a.Candidates; c.Enabled && (c.Every <= 0 || c.Batch <= 0 || c.RescoreEvery <= 0 || c.PostsLimit < 0 ||
		c.PostsLimit > 0 && c.PostsWindow <= 0 || c.Medium <= 0 || c.High <= c.Medium || c.High > 1) {
		errs = append(errs, errors.New("analysis.candidates needs every, batch and rescore_every > 0, 0 < medium < high <= 1, posts_limit >= 0 and posts_window > 0 with posts when enabled"))
	}
	if l := a.Location; l.Enabled && (l.Publish != LocationPublishAll && l.Publish != LocationPublishPublic ||
		l.ConsumerGroup == "" || l.Every <= 0 || l.Batch <= 0) {
		errs = append(errs, errors.New("analysis.location needs publish all or public, consumer_group, and every and batch > 0 when enabled"))
	}
	if l := a.Location; l.Reread < 0 || l.Reread > 0 && !l.Enabled {
		errs = append(errs, errors.New("analysis.location.reread is a round number (0: none) and needs analysis.location.enabled"))
	}
	if au := a.Audience; au.Enabled && (au.KeepDays < 31 || au.Every <= 0 || au.Batch <= 0) {
		errs = append(errs, errors.New("analysis.audience needs keep_days >= 31, and every and batch > 0 when enabled"))
	}
	if m := a.Audience.Mix; m.Enabled && (!a.Audience.Enabled || m.WindowDays < 1 || m.WindowDays >= a.Audience.KeepDays ||
		m.After < 0 || m.After >= 24*time.Hour || m.Every <= 0 || m.Batch <= 0) {
		errs = append(errs, errors.New("analysis.audience.mix needs analysis.audience.enabled, window_days from 1 to keep_days - 1, after from 0 to 24h, and every and batch > 0 when enabled"))
	}
	if c := a.Clients; c.Enabled && c.ConsumerGroup == "" {
		errs = append(errs, errors.New("analysis.client_sources needs consumer_group when enabled"))
	}
	if n := a.Names; n.Enabled && n.ConsumerGroup == "" {
		errs = append(errs, errors.New("analysis.tracked_names needs consumer_group when enabled"))
	}
	if b := a.Brands; b.Enabled && b.ConsumerGroup == "" {
		errs = append(errs, errors.New("analysis.tracked_brands needs consumer_group when enabled"))
	}
	if n := a.Names; n.Apply && (!n.Enabled || n.DailyLimit < 1 || n.HeldDays < 0) {
		errs = append(errs, errors.New("analysis.tracked_names.apply needs enabled, daily_limit >= 1 and held_days >= 0"))
	}
	for key, list := range map[string][]string{"release": a.Names.Release, "hold_back": a.Names.HoldBack} {
		for _, c := range list {
			if _, _, err := NameChoice(c); err != nil {
				errs = append(errs, fmt.Errorf("analysis.tracked_names.%s: %w", key, err))
			}
		}
	}
	if d := a.Dialect; d.Enabled && (!a.Audience.Enabled || d.ModelID < 0 || d.MinConfidence < 0 || d.MinConfidence > 1 || d.MaxModelMiB < 1) {
		errs = append(errs, errors.New("analysis.dialect needs analysis.audience.enabled, model_id >= 0, min_confidence from 0 to 1, and max_model_mib >= 1 when enabled"))
	}
	if q := a.Media.QR; q.Enabled && (q.FrameSide < 256 || q.FrameSide > 4096) {
		errs = append(errs, errors.New("analysis.media.qr.frame_side must be from 256 to 4096 when enabled"))
	}
	if f := a.Media.FacebookResults; f.PublishStored && (!f.Publish || f.StoredBatch < 1 || f.StoredBatch > 5000) {
		errs = append(errs, errors.New("analysis.media.facebook_results: publish_stored needs publish, and stored_batch from 1 to 5000"))
	}
	if c := a.Media.Compare; c.Enabled {
		p, ok := a.Providers[c.Provider]
		if !ok || p.Kind != "openai_compat" || p.APIKey != "" || !strings.HasPrefix(p.BaseURL, "http://") {
			errs = append(errs, fmt.Errorf("analysis.media.compare.provider %q must name an openai_compat provider of our own in analysis.providers: http:// and no API key", c.Provider))
		} else if p.Timeout < c.Timeout {
			errs = append(errs, fmt.Errorf("analysis.providers.%s.timeout must be at least analysis.media.compare.timeout", c.Provider))
		}
		if c.Model == "" || c.Share <= 0 || c.Share > 1 || c.MaxImages < 1 || c.MaxImages > MaxCompared || c.Timeout <= 0 || c.Timeout > 30*time.Minute {
			errs = append(errs, fmt.Errorf("analysis.media.compare needs model, share over 0 and at most 1, max_images from 1 to %d, and timeout over 0 and at most 30m when enabled", MaxCompared))
		}
	}
	if c := a.Media.Video.Compare; c.Enabled {
		p, ok := a.Providers[c.Provider]
		switch {
		case !ok || p.Kind != "openai_compat" || p.APIKey != "" || !strings.HasPrefix(p.BaseURL, "http://") || p.TranscribeModel == "":
			errs = append(errs, fmt.Errorf("analysis.media.video.compare.provider %q must name an openai_compat provider of our own in analysis.providers: http://, no API key, with a transcribe_model", c.Provider))
		case a.Media.Video.STTProvider == "" || a.Media.Video.STTProvider == c.Provider:
			errs = append(errs, errors.New("analysis.media.video.compare compares with stt_provider: it needs another one there"))
		case p.Timeout < c.Timeout:
			errs = append(errs, fmt.Errorf("analysis.providers.%s.timeout must be at least analysis.media.video.compare.timeout", c.Provider))
		}
		if c.Videos < 1 || c.Videos > 100 || c.PerAccount < 1 || c.StopAfter <= 0 || c.StopAfter > 30*24*time.Hour || c.Timeout <= 0 || c.Timeout > 30*time.Minute ||
			c.SplitSeconds != 0 && (c.SplitSeconds < 20 || c.SplitSeconds > 35) {
			errs = append(errs, errors.New("analysis.media.video.compare needs videos from 1 to 100, per_account at least 1, stop_after over 0 and at most 720h, timeout over 0 and at most 30m, and split_seconds 0 or from 20 to 35 when enabled"))
		}
	}
	if d := a.Media.Batch.After; d < 0 {
		errs = append(errs, fmt.Errorf("analysis.media.batch.after %s must be 0 (old posts' pictures only) or more", d))
	}
	if b := a.Media.Batch; b.Enabled && (b.MaxRequests < 1 || b.MaxRequests > 10000 || b.MaxBytes < 1<<20 || b.MaxBytes > 200<<20 ||
		b.MaxWait <= 0 || b.MaxWait+MediaBatchSending > a.Batch.SubmitLease || b.MaxOpen < 1) {
		errs = append(errs, fmt.Errorf("analysis.media.batch needs max_requests from 1 to 10000, max_bytes from 1 MiB to 200 MiB, max_wait over 0 and at least %s below analysis.batch.submit_lease, and max_open >= 1 when enabled", MediaBatchSending))
	}
	if w := a.Batch.CommentsWait; w < 0 || w > 12*time.Hour {
		errs = append(errs, fmt.Errorf("analysis.batch.comments_wait %s: want 0 to 12h", w))
	}
	if a.MediaContext.ClientWait > 0 && !a.Media.PagesFirst {
		errs = append(errs, errors.New("analysis.media_context.client_wait needs analysis.media.pages_first: these posts' files go before all others"))
	}
	if w := a.Batch.TitleWait; w < 0 || w > 6*time.Hour {
		errs = append(errs, fmt.Errorf("analysis.batch.title_wait %s: want 0 to 6h", w))
	}
	if a.Media.RecentFirst < 0 || a.Media.DeadlineWithin < 0 || a.Media.DeadlineShare < 0 || a.Media.DeadlineShare > 1 {
		errs = append(errs, errors.New("analysis.media.recent_first and deadline_within must be >= 0, deadline_share from 0 to 1"))
	}
	if a.Media.RecentFirst > 0 && a.Media.DeadlineShare > 0 && a.Media.DeadlineWithin == 0 {
		errs = append(errs, errors.New("analysis.media.deadline_within must be > 0 for deadline_share's claims with recent_first"))
	}
	// Under three, ordinary speech would be cut ("no, no, no").
	if n := a.Media.Video.STTMaxRepeats; n != 0 && (n < 3 || n > 100) {
		errs = append(errs, errors.New("analysis.media.video.stt_max_repeats must be 0 (off) or from 3 to 100"))
	}
	// A cut is looked for in a piece's last 10 seconds, and the text limit of
	// a piece (speech.MaxTokens) is made for about half a minute.
	if n := a.Media.Video.STTSplitSeconds; n != 0 && (n < 20 || n > 35) {
		errs = append(errs, errors.New("analysis.media.video.stt_split_seconds must be 0 (off) or from 20 to 35"))
	}
	if n := a.Media.Video.STTAhead; n < 0 || n > 20 {
		errs = append(errs, errors.New("analysis.media.video.stt_ahead must be 0 to 20"))
	}
	if a.Media.Video.Enabled && a.Media.Video.STTProvider != "" {
		p, ok := a.Providers[a.Media.Video.STTProvider]
		if !ok {
			errs = append(errs, fmt.Errorf("analysis.media.video.stt_provider %q is not in analysis.providers", a.Media.Video.STTProvider))
		}
		// A pool of servers takes one video each: fewer transcriptions at
		// once than servers would leave some idle.
		if n := len(p.BaseURLs); ok && n > 0 && a.Media.Video.STTConcurrency < n {
			errs = append(errs, fmt.Errorf("analysis.media.video.stt_concurrency %d is below the %d servers of analysis.providers.%s.base_urls",
				a.Media.Video.STTConcurrency, n, a.Media.Video.STTProvider))
		}
	}
	if _, err := time.LoadLocation(a.Timezone); err != nil {
		errs = append(errs, fmt.Errorf("analysis.timezone: %w", err))
	}
	if a.Limits.MaxAttempts <= 0 {
		errs = append(errs, errors.New("analysis.limits.max_attempts must be > 0"))
	}
	switch a.Topics.SchemaIDs {
	case "all", "topics", "none":
	default:
		errs = append(errs, fmt.Errorf("analysis.topics.schema_ids %q is not all, topics or none", a.Topics.SchemaIDs))
	}
	if a.Topics.Dynamic {
		if a.Topics.ApproveMinItems <= 0 {
			errs = append(errs, errors.New("analysis.topics.approve_min_items must be > 0"))
		}
		if r := a.Topics.Rest; r.After < 24*time.Hour || r.MinShare <= 0 || r.MinShare >= 0.01 {
			errs = append(errs, errors.New("analysis.topics.rest: after must be at least 24h, min_share above 0 and below 0.01"))
		}
		if c := a.Topics.Curation; c.Provider != "" {
			if _, ok := a.Providers[c.Provider]; !ok {
				errs = append(errs, fmt.Errorf("analysis.topics.curation.provider %q is not in analysis.providers", c.Provider))
			}
			if c.Model == "" {
				errs = append(errs, errors.New("analysis.topics.curation.model is empty"))
			}
		}
	}
	if a.Entities.Auto && (a.Entities.MinSeen <= 0 || a.Topics.Curation.Provider == "") {
		errs = append(errs, errors.New("analysis.entities.auto needs min_seen > 0 and analysis.topics.curation.provider"))
	}
	if b := a.Bots; b.Enabled {
		if b.Window <= 0 || b.MinItems <= 0 || b.CoordinationAuthors < 2 {
			errs = append(errs, errors.New("analysis.bots: window and min_items must be > 0, coordination_authors >= 2"))
		}
		if b.SuspectedScore <= 0 || b.LikelyScore < b.SuspectedScore || b.LikelyScore > 100 {
			errs = append(errs, errors.New("analysis.bots: need 0 < suspected_score <= likely_score <= 100"))
		}
	}
	return errors.Join(errs...)
}

// ValidContractKind reports whether k is "type/role" with a type and a role
// of the contract's MediaType and MediaRole, in lower case without their
// prefixes ("image/content").
func ValidContractKind(k string) bool {
	if p, rest, ok := strings.Cut(k, ":"); ok {
		if p == "" || strings.Trim(p, "abcdefghijklmnopqrstuvwxyz") != "" {
			return false
		}
		k = rest
	}
	t, r, ok := strings.Cut(k, "/")
	if !ok || t == "unspecified" || r == "unspecified" {
		return false
	}
	_, tok := contentv1.MediaType_value["MEDIA_TYPE_"+strings.ToUpper(t)]
	_, rok := contentv1.MediaRole_value["MEDIA_ROLE_"+strings.ToUpper(r)]
	return tok && rok && t == strings.ToLower(t) && r == strings.ToLower(r)
}
