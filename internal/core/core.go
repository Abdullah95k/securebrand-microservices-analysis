// Package core holds the analysis service's domain types, shared by the
// adapters, the store, the pipeline and the evaluation harness.
package core

import (
	"slices"
	"strings"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/location"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// Kinds of content items.
const (
	KindPost    = "post"
	KindComment = "comment"
	KindReply   = "reply"
)

// Item statuses.
const (
	StatusVisible  = "visible"
	StatusDeleted  = "deleted"
	StatusRedacted = "redacted"
)

// Routes.
const (
	RouteComment    = "comment"
	RoutePost       = "post"
	RouteImage      = "image"
	RouteVideo      = "video"
	RouteEscalation = "escalation"
	RouteAudit      = "audit"
	// RouteKeywords: the keyword variants (analysis.keywords), with their
	// own budget line.
	RouteKeywords = "keywords"
	// RouteEmbed: the embed role when it calls an outside provider
	// (analysis.embed.provider, owner D-094), with its own budget line.
	RouteEmbed = "embed"
)

// Lanes.
const (
	LaneBatch    = "batch"
	LaneRealtime = "realtime"
)

// Queue priorities. Background is the comment sample; history (IsHistory)
// comes behind everything else.
const (
	PriorityUrgent     = 0
	PriorityNormal     = 1
	PriorityBackground = 2
	PriorityHistory    = 3
)

// IsHistory reports whether something published at published was already
// more than after old when it was seen (analysis.history.after; the master,
// 23 Dec 2026). An unknown time, or after 0, is not history.
func IsHistory(published, seen time.Time, after time.Duration) bool {
	return after > 0 && !published.IsZero() && !seen.IsZero() && seen.Sub(published) > after
}

// The places of the old items (history) in the order they are read in while
// analysis.history.newest_first is on: posts, then the comments of the
// sample, then the other comments (the top ones, those of hot accounts, those
// naming a brand). The sample comes first because it is the fair base for
// percentages. OldUnknown: queued before the order was kept.
const (
	OldUnknown = 0
	OldPost    = 1
	OldSample  = 2
	OldComment = 3
	// OldFull is outside that order: an old comment of the set read in full
	// (analysis.comments.full), which waits for that set's own money alone.
	OldFull = 9
)

// OldOrder is an item's place in that order, by its ID alone. A comment in
// the sample (InSample) that is also read for another reason counts as the
// sample's: without it the base would lack the loudest comments.
func OldOrder(contentID string, share float64) int {
	_, rest, _ := strings.Cut(contentID, ":")
	switch {
	case strings.HasPrefix(rest, "post:"):
		return OldPost
	case InSample(contentID, share):
		return OldSample
	}
	return OldComment
}

// Item is a content item, decoded by an adapter from the platform's contract
// (content.post.v1, content.comment.v1) or from fbs's own fb.* topics.
type Item struct {
	ContentID      string
	Platform       string // facebook | instagram | tiktok | x | telegram | youtube
	Kind           string // post | comment | reply
	SourceID       string
	SourceName     string
	ThreadID       string
	ParentID       string
	AuthorKey      []byte
	AuthorIsSource bool
	CreatedAt      time.Time
	ObservedAt     time.Time
	Text           string
	LangHint       string
	Hashtags       []string
	MediaIDs       []string
	// SharedMediaIDs: the files of the post that this one shares, when they
	// were collected with it. Not stored.
	SharedMediaIDs []string
	Status         string
	// RemoveSpans are byte ranges of the text that carry no content of
	// their own (tagged accounts), for the analyzable check.
	RemoveSpans []textnorm.Span
	// From the platform's contract (zero for fbs's own topics): the
	// envelope.version that brought this text, a comment's depth (0 on the
	// post, 1+ for replies), and the author's account ID ("" when the
	// platform hides the author).
	Version  int64
	Depth    int
	AuthorID string
	// Captions: a post's caption track, used as its video's transcript
	// (the uploader's captions first, then the platform's speech-to-text;
	// never a machine translation), with its language and source.
	Captions       string
	CaptionsLang   string
	CaptionsSource string
	// Backfill: the collector sent it from a backfill (the contract's
	// provenance.mode CRAWL_MODE_BACKFILL), not as live work, so it is
	// history, analysed behind everything else (Pipeline.Plan). Not stored.
	Backfill bool
	// TitleOnly: a YouTube post that came with a title and no description.
	// Its collector says the same of one not read yet and of one that isn't
	// there. Not stored (analysis.batch.title_wait).
	TitleOnly bool
	// More: the post came from a list that doesn't show all of its pictures and
	// videos, and the rest comes with its own page, for Instagram about a day
	// later. Not stored (analysis.media_context.wait).
	More bool
	// Selection: the comment came with a reading that left others of its post
	// out, because its page is followed lightly (the owner's D-232), and says
	// which it took: "top", the platform's own best, or "newest". Empty: all
	// were asked for. It is read by the same rules as every other one, the
	// sample's too: that stands for the comments held here unread, not for a
	// post's (contract v1.23.1). Kept with a comment held unread, not with one
	// that is read.
	Selection string
	// Accounts the record names, with their handles and display names: its
	// account, its author, and the accounts it mentions, tags or has as
	// co-authors (the owner, 20 Dec 2026: names, not only IDs). Kept in
	// analysis.accounts, latest name first.
	Accounts []Account
	// AuthorNameRead: the author's display name was read for where they
	// are from (analysis.location, owner D-101), at ingest, before the
	// comment sample; AuthorLocation is what it states (often nothing).
	// Only these observations are kept, never the name for this.
	AuthorNameRead bool
	AuthorLocation []location.Observation
	// Counted: the record carried the comment's counts, and Score is its
	// likes (else the reactions' total) plus its replies (CommentCounts).
	Counted bool
	Score   int64
	// ReadAs is set on a held comment that climbed into its post's top
	// comments (ReadTop), or an older one the sample takes in since its share
	// went up (ReadSample); never decoded.
	ReadAs string
	// ReadReason is why a stored item was read (content_items.read_reason:
	// ReadPost, ReadBrand, ReadHot, ReadTop, ReadSample; empty when read
	// before D-093). Loaded with the item to be analysed, never decoded;
	// published on analysis.result.v1 (contracts v1.6.0).
	ReadReason string
}

// Account is an account as a record names it, at the time.
type Account struct {
	ID          string // "<platform>:account:<native id>"; fbs's pages "fb:page:<id>"
	Platform    string
	Handle      string
	DisplayName string
	URL         string
}

// AccountProfile is an account's own record (content.account.v1): its
// names and its bio, for the candidate scores. Partial: only the fields
// that are set are known; an empty one never blanks a stored value.
type AccountProfile struct {
	Account
	Bio         string
	BioLanguage string
	Version     int64 // envelope.version: the highest wins
	Partial     bool
}

// LocationRecord is what an account's own record (content.account.v1)
// states about where it is (owner D-101): observations only, never the
// text they came from.
type LocationRecord struct {
	AccountID    string
	Version      int64 // envelope.version: the highest wins
	Partial      bool  // a partial record replaces nothing stored
	Observations []location.Observation
}

// Candidate is a discovery candidate (discovery.candidate.v1) as received:
// its Kafka key (target platform and account reference), used again for
// its score, and the record itself.
type Candidate struct {
	Key            string
	TargetPlatform string // the contract's code: fb, ig, tt, yt
	AccountID      string
	Handle         string
	EventID        string
	FoundAt        time.Time
	Record         []byte
}

// PlatformCode is the contract's platform code of a contract ID
// ("fb:comment:1" -> "fb"); "" when the ID has no code.
func PlatformCode(id string) string {
	for i := 0; i < len(id); i++ {
		if id[i] == ':' {
			return id[:i]
		}
	}
	return ""
}

// FromContract reports whether the item came through the platform's
// contract (it has an envelope version), so its results may be published
// on the contract's topics.
func (it *Item) FromContract() bool { return it.Version > 0 }

// Analyzable reports whether the item has text worth analysing.
func (it *Item) Analyzable() bool { return textnorm.Analyzable(it.Text, it.RemoveSpans) }

// fbFile is how the contract's records name a file of Facebook.
const fbFile = "fb:media:"

// FileID is one ID for a file, whoever names it. fbs announces its files under
// IDs of its own ("<id>"), while the contract's records name the same file
// "fb:media:<id>"; every other file has one ID everywhere.
func FileID(mediaID string) string {
	if id, ok := strings.CutPrefix(mediaID, fbFile); ok && id != "" {
		return id
	}
	return mediaID
}

// FileForms are the IDs that a file's job may have here: as its collector
// announced it.
func FileForms(mediaID string) []string {
	if id := FileID(mediaID); id != mediaID {
		return []string{mediaID, id}
	}
	if strings.Contains(mediaID, ":") {
		return []string{mediaID}
	}
	return []string{mediaID, fbFile + mediaID}
}

// Files are the IDs (FileID) of the files that the item names, the
// shared post's after its own, each once.
func (it *Item) Files() []string {
	out := make([]string, 0, len(it.MediaIDs)+len(it.SharedMediaIDs))
	for _, ids := range [][]string{it.MediaIDs, it.SharedMediaIDs} {
		for _, id := range ids {
			if id = FileID(id); !slices.Contains(out, id) {
				out = append(out, id)
			}
		}
	}
	return out
}

// InputHash is the item's analysis idempotency key.
func (it *Item) InputHash() []byte { return textnorm.InputHash(it.Kind, it.Text, it.MediaIDs) }

// MediaJob is a downloaded media file to analyse and acknowledge.
type MediaJob struct {
	MediaID        string
	OwnerContentID string
	// OwnerKind is the owner's entity kind (MediaReady.owner_kind: post,
	// comment, account, audio, playlist); empty when not announced.
	OwnerKind string
	Platform  string
	SourceID  string
	// Kind: photo | video | reel | thumbnail | comment_photo | comment_gif |
	// sticker | comment_video | cover | profile_pic | image | gif | audio.
	Kind        string
	Bucket      string
	Key         string
	Size        int64
	ContentType string
	DurationMS  int64
	AltText     string
	DeleteAfter time.Time
	// AckFormat selects the acknowledgement: AckFB (fb.media.processed.v1)
	// or AckContract (the contract's content.media.processed.v1).
	AckFormat string
	// From the contract (content.media.ready.v1): the media's role
	// (content, attachment, cover, thumbnail...; Kind holds its type), the
	// file's hex SHA-256 and the announcement's attempt (1 for the first).
	Role    string
	Sha256  string
	Attempt int
	// ReceivedAt is when the file was first announced, and Tries how many
	// times it has been claimed, this time included (both set when claimed).
	ReceivedAt time.Time
	Tries      int
	// History: marked as the file of an old post or comment (IsHistory),
	// which goes after those of new ones (set when claimed).
	History bool
	// BatchOff: a batch gave no usable answer for this picture, so it goes
	// alone, in real time (set when claimed).
	BatchOff bool
	// NotChosen: acknowledged without being read, as its comment wasn't
	// chosen for reading; the comment has been chosen since (set when claimed).
	NotChosen bool
}

// Media acknowledgement formats.
const (
	AckFB       = "fb"
	AckContract = "contract"
)

// MediaGone says a media file was deleted from storage
// (content.media.deleted.v1): a job still waiting for it can't run.
type MediaGone struct {
	MediaID  string
	Platform string
	Reason   string
}

// NeverStored is the Reason of a file that its post or comment names and that
// will never come (contracts v1.24.0).
const NeverStored = "never_stored"

// OwnPicture reports an account's own profile picture or banner, a page's or
// a commenter's (store.mediaOwn is the same in SQL).
func (m *MediaJob) OwnPicture() bool { return m.Role == "profile_picture" || m.Role == "banner" }

// IsVideo reports whether the job is a video.
func (m *MediaJob) IsVideo() bool {
	switch m.Kind {
	case "video", "reel", "comment_video":
		return true
	}
	return false
}

// Erasure deletes everything of an author or a source.
type Erasure struct {
	RequestID string
	// Subject: author | source.
	Subject   string
	AuthorKey []byte
	SourceID  string
}

// Sentiment labels.
const (
	SentimentPositive = "positive"
	SentimentNegative = "negative"
	SentimentNeutral  = "neutral"
	SentimentMixed    = "mixed"
)

// Result is one item's validated analysis.
type Result struct {
	Lang                  string   `json:"lang"`
	Dialect               string   `json:"dialect"`
	Script                string   `json:"script"`
	CodeSwitch            bool     `json:"code_switch"`
	Sentiment             string   `json:"sentiment"`
	Score                 float64  `json:"score"`
	Confidence            float64  `json:"confidence"`
	CalibratedConfidence  float64  `json:"calibrated_confidence"`
	Entities              []Entity `json:"entities"`
	Topics                []string `json:"topics"`
	Keywords              []string `json:"keywords"`
	Intent                string   `json:"intent"`
	Emotion               string   `json:"emotion"`
	Toxicity              string   `json:"toxicity"`
	Hate                  bool     `json:"hate"`
	Threat                bool     `json:"threat"`
	Harassment            bool     `json:"harassment"`
	Spam                  bool     `json:"spam"`
	Sarcasm               bool     `json:"sarcasm"`
	Urgent                bool     `json:"urgent"`
	PrivatePersonMentions int      `json:"private_person_mentions"`
	Refused               bool     `json:"refused,omitempty"`
	// AdType: own | paid | hidden | sale, "" when the item is not an ad.
	AdType string `json:"ad_type,omitempty"`
	// Legal lists possible legal or platform-policy breaches (for review).
	Legal []string `json:"legal,omitempty"`
	// NewTopics are the model's proposals for topics missing from the
	// taxonomy; the pipeline resolves them into Topics before storage.
	NewTopics []TopicProposal `json:"-"`
	// NotAbout are names of our list that stand in a post's text and that it
	// isn't about, by the model's own answer (prompt.Form.Named: on trial only).
	NotAbout []string `json:"not_about,omitempty"`
}

// TopicProposal is a topic the model found missing from the taxonomy.
type TopicProposal struct {
	EN     string `json:"en"`
	AR     string `json:"ar"`
	Parent string `json:"parent"`
}

// Entity is an entity mention with the sentiment toward it.
type Entity struct {
	// ID is the registry id once linked ("" when unknown).
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Type       string  `json:"type"`
	Sentiment  string  `json:"sentiment"`
	Score      float64 `json:"score"`
	Confidence float64 `json:"confidence"`
	Aspect     string  `json:"aspect"`
	// Origin: text | image | video: where the name stands. A post read with its
	// pictures and videos can have names that only they show.
	Origin string `json:"origin,omitempty"`
}

// TranscriptPieces says how sound was cut for a speech model that hears only
// so much at a time. The counts are of pieces.
type TranscriptPieces struct {
	// Rule: the way it was cut and prepared (speech.Rule).
	Rule string `json:"rule"`
	Sent int    `json:"sent"`
	// Skipped: silent, or too short for a word.
	Skipped int `json:"skipped,omitempty"`
	// AtLimit: of those sent, whose text reached the limit and probably
	// breaks off.
	AtLimit int `json:"at_limit,omitempty"`
}

// MediaResult is a validated image or video analysis.
type MediaResult struct {
	Logos       []Logo   `json:"logos"`
	TextInImage string   `json:"text_in_image"`
	Description string   `json:"description"`
	Labels      []string `json:"labels"`
	PeopleCount int      `json:"people_count"`
	Sentiment   string   `json:"sentiment"`
	Score       float64  `json:"score"`
	Confidence  float64  `json:"confidence"`
	Entities    []Entity `json:"entities"`
	Topics      []string `json:"topics"`
	Transcript  string   `json:"transcript,omitempty"`
	// TranscriptLang and TranscriptSource: the transcript's language, and
	// where it came from ("platform_captions", or the speech-to-text
	// model).
	TranscriptLang   string `json:"transcript_lang,omitempty"`
	TranscriptSource string `json:"transcript_source,omitempty"`
	// TranscriptCut: how many characters of the speech model's repeating
	// itself were cut; "…" marks where a phrase was.
	TranscriptCut int `json:"transcript_cut,omitempty"`
	// TranscriptPieces: the sound went to the speech model in pieces
	// (analysis.media.video.stt_split_seconds). Nil: whole.
	TranscriptPieces *TranscriptPieces `json:"transcript_pieces,omitempty"`
	AdType           string            `json:"ad_type,omitempty"`
	Legal            []string          `json:"legal,omitempty"`
	// QRCodes were read by a library, not by the model (package qr).
	QRCodes []QRCode `json:"qr_codes,omitempty"`
	// Screenshot and NewsCard: nil when the image isn't one, or when the
	// model wasn't asked.
	Screenshot *Screenshot `json:"screenshot,omitempty"`
	NewsCard   *NewsCard   `json:"news_card,omitempty"`
}

// Kinds of a customer's screenshot (the contract's ScreenshotKind, in lower
// case).
const (
	ShotSpeedTest     = "speed_test"
	ShotNoSignal      = "no_signal"
	ShotAppError      = "app_error"
	ShotFailedPayment = "failed_payment"
	ShotSupportChat   = "support_chat"
)

// Screenshot is a customer's photo or screenshot of a problem with a
// company or an app, or of a speed test. Phone, card, account and transfer
// numbers are masked in it; the model is told to leave the customer's name
// out. A value that couldn't be read is nil.
type Screenshot struct {
	Kind         string   `json:"kind"`
	EntityID     string   `json:"entity_id,omitempty"`
	EntityName   string   `json:"entity_name,omitempty"`
	DownloadMbps *float64 `json:"download_mbps,omitempty"`
	UploadMbps   *float64 `json:"upload_mbps,omitempty"`
	PingMS       *float64 `json:"ping_ms,omitempty"`
	Amount       *float64 `json:"amount,omitempty"`
	// Currency is an ISO 4217 code, only with an amount.
	Currency   string  `json:"currency,omitempty"`
	ErrorText  string  `json:"error_text,omitempty"`
	Confidence float64 `json:"confidence"`
}

// Kinds of a news card (the contract's NewsCardKind, in lower case).
const (
	CardNews  = "news"
	CardQuote = "quote"
)

// NewsCard is what a designed news or quote card says: never that the page
// it names published it, and never whether it is true.
type NewsCard struct {
	Kind string `json:"kind"`
	// ClaimedID and ClaimedName: the outlet or official page whose name is
	// on the card, as written there.
	ClaimedID   string `json:"claimed_entity_id,omitempty"`
	ClaimedName string `json:"claimed_name,omitempty"`
	Headline    string `json:"headline"`
	SpeakerID   string `json:"speaker_entity_id,omitempty"`
	SpeakerName string `json:"speaker_name,omitempty"`
	// PrintedDate is YYYY-MM-DD, "" when missing or partial.
	PrintedDate string  `json:"printed_date,omitempty"`
	Confidence  float64 `json:"confidence"`
}

// Kinds of a QR code (the contract's QrKind, in lower case).
const (
	QRLink    = "link"
	QRPhone   = "phone"
	QRPayment = "payment"
	QRWiFi    = "wifi"
	QROther   = "other"
)

// QRCode is what one QR code holds, without what must not be kept: a Wi-Fi
// password, a login secret, the name on a contact card.
type QRCode struct {
	Kind string `json:"kind"`
	// Content is the link, the Wi-Fi network's name, the shop's name, or
	// the text.
	Content string `json:"content,omitempty"`
	// Domain is a link's registrable domain, such as example.iq.
	Domain string `json:"domain,omitempty"`
	// Phone is in international form (E.164).
	Phone      string `json:"phone,omitempty"`
	MerchantID string `json:"merchant_id,omitempty"`
	// Withheld: something in the code was read and left out.
	Withheld bool `json:"withheld,omitempty"`
	// FrameMS is, in a video, when the first frame it is in is shown.
	FrameMS int64 `json:"frame_ms,omitempty"`
}

// Logo is a brand logo seen in an image.
type Logo struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Type is what it stands for (prompt.LogoTypes); empty when it wasn't
	// asked for (analysis.media.logo_types).
	Type       string  `json:"type,omitempty"`
	Confidence float64 `json:"confidence"`
}

// Provenance records how a result was produced.
type Provenance struct {
	Provider        string
	Model           string
	PromptVersion   string
	TaxonomyVersion string
	SchemaVersion   string
	Route           string
	Lane            string
	Fallback        bool
	AnalyzedAt      time.Time
	RequestID       string
	// Routing: why the item took its lane (urgent_source, tracked_entity or
	// normal); MatchedEntityIDs: the tracked entities found in it.
	Routing          string
	MatchedEntityIDs []string
	// KeywordEntityIDs are the registry entities whose aliases the entity
	// finder found in the item's text, unambiguously, tracked or not: a
	// mention of one of them was found by keyword (matched_by, contracts
	// v1.4.0); the model's other mentions were found by the AI.
	KeywordEntityIDs []string
}

// RouteFor picks the route of an item from its kind and length: short posts
// read like comments. One without a text of its own is read for its pictures
// and videos, as a post.
func RouteFor(it *Item, postShortChars int) string {
	if n := len([]rune(it.Text)); it.Kind == KindPost && (n == 0 || n > postShortChars) {
		return RoutePost
	}
	return RouteComment
}

// AuthorSignals is an author's behaviour over the bot-scoring window.
// Shares are of the author's items in the window.
type AuthorSignals struct {
	Platform  string
	AuthorKey []byte
	// Keys are the keys the author's items are stored under: AuthorKey
	// alone, or the codes of a Facebook person counted by their handle.
	Keys       [][]byte
	Items      int
	ActiveDays int
	// MaxPerHour is the most items in one clock hour; ActiveHours the
	// distinct hours of the day (Iraq time) the author posted in.
	MaxPerHour  int
	Sources     int
	ActiveHours int
	// Repeated: the same substantial text posted in three or more threads.
	Repeated float64
	// Coordinated: a substantial text that several other authors posted on
	// the same day; CoordinatedItems counts them, CoordinatedTexts the
	// different texts among them.
	Coordinated      float64
	CoordinatedItems int
	CoordinatedTexts int
	// Fast: comments within a minute of their post (of FastBase comments
	// whose post is known).
	Fast     float64
	FastBase int
	// Spammy: spam, advertising or scams according to the analyses.
	Spammy              float64
	FirstSeen, LastSeen time.Time
}

// PerDay is the author's average items per active day.
func (s AuthorSignals) PerDay() float64 { return float64(s.Items) / float64(max(s.ActiveDays, 1)) }
