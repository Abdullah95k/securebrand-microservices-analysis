// Package ametrics re-exports sb-analysis's Prometheus metrics
// (sb_analysis_*), defined in internal/platform/metrics/analysis.go.
package ametrics

import "github.com/abdullah95k/securebrand-microservices-analysis/internal/platform/metrics"

var (
	Ingested          = metrics.AnalysisIngested
	Undecodable       = metrics.AnalysisUndecodable
	Tombstones        = metrics.AnalysisTombstones
	IngestPaused      = metrics.AnalysisIngestPaused
	CommentsHolding   = metrics.AnalysisCommentsHolding
	CommentsLeftOut   = metrics.AnalysisCommentsLeftOut
	CommentsLight     = metrics.AnalysisCommentsLight
	NamedEntities     = metrics.AnalysisNamedEntities
	IngestPostsPaused = metrics.AnalysisIngestPostsPaused
	IngestRecords     = metrics.AnalysisIngestRecords
	IngestStore       = metrics.AnalysisIngestStore
	IngestRetries     = metrics.AnalysisIngestRetries
	IngestDelay       = metrics.AnalysisIngestDelay
	CommentTopsWait   = metrics.AnalysisCommentTopsWait
	PostsWaiting      = metrics.AnalysisPostsWaiting
	Analyzed          = metrics.AnalysisAnalyzed
	ItemsFailed       = metrics.AnalysisItemsFailed
	Requests          = metrics.AnalysisRequests
	RequestSecs       = metrics.AnalysisRequestSecs
	Tokens            = metrics.AnalysisTokens
	CostUSD           = metrics.AnalysisCostUSD
	Fallbacks         = metrics.AnalysisFallbacks
	Repairs           = metrics.AnalysisRepairs
	Refusals          = metrics.AnalysisRefusals
	RateFallback      = metrics.AnalysisRateFallback
	FollowUps         = metrics.AnalysisFollowUps
	ToppedUp          = metrics.AnalysisToppedUp
	Deduplicated      = metrics.AnalysisDeduplicated
	ReadWithMedia     = metrics.AnalysisReadWithMedia
	PostWaits         = metrics.AnalysisPostWaits
	PostsWaitMedia    = metrics.AnalysisPostsWaitMedia
	DeadLetters       = metrics.AnalysisDeadLetters
	QueueDepth        = metrics.AnalysisQueueDepth
	QueueAge          = metrics.AnalysisQueueAge
	SpentToday        = metrics.AnalysisSpentToday
	BudgetUSD         = metrics.AnalysisBudgetUSD
	OldLineToday      = metrics.AnalysisOldLineToday
	OldLineLeft       = metrics.AnalysisOldLineLeft
	FullLineToday     = metrics.AnalysisFullLineToday
	FullLineLeft      = metrics.AnalysisFullLineLeft
	FullWaiting       = metrics.AnalysisFullWaiting
	FullQueued        = metrics.AnalysisFullQueued
	BudgetPaused      = metrics.AnalysisBudgetPaused
	BudgetHeld        = metrics.AnalysisBudgetHeld
	OpenBatches       = metrics.AnalysisOpenBatches
	BatchLastPoll     = metrics.AnalysisBatchLastPoll
	BatchLastCollect  = metrics.AnalysisBatchLastCollect
	BatchUnanswered   = metrics.AnalysisBatchUnanswered
	ProviderNoCredit  = metrics.AnalysisProviderNoCredit
	Media             = metrics.AnalysisMedia
	MediaPagePictures = metrics.AnalysisMediaPagePictures
	PastTaken         = metrics.AnalysisPastTaken
	PastWaiting       = metrics.AnalysisPastWaiting
	CandidatesWaiting = metrics.AnalysisCandidatesWaiting
	Topics            = metrics.AnalysisTopics
	Screenshots       = metrics.AnalysisScreenshots
	NewsCards         = metrics.AnalysisNewsCards
	MediaAtRisk       = metrics.AnalysisMediaAtRisk
	MediaAtRiskNew    = metrics.AnalysisMediaAtRiskNew
	MediaAtRiskOwn    = metrics.AnalysisMediaAtRiskOwn
	MediaPending      = metrics.AnalysisMediaPending
	MediaBatches      = metrics.AnalysisMediaBatches
	MediaInBatch      = metrics.AnalysisMediaInBatch
	QRFiles           = metrics.AnalysisQRFiles
	FBResults         = metrics.AnalysisFBResults
	FBWaiting         = metrics.AnalysisFBWaiting
	MediaComparisons  = metrics.AnalysisMediaComparisons
	SpeechComparisons = metrics.AnalysisSpeechComparisons
	QRCodes           = metrics.AnalysisQRCodes
	Embedded          = metrics.AnalysisEmbedded
	EmbedPending      = metrics.AnalysisEmbedPending
	EmbedOld          = metrics.AnalysisEmbedOld
	EmbedSecs         = metrics.AnalysisEmbedSecs
	FacesRequests     = metrics.AnalysisFacesRequests
	FacesRequestSecs  = metrics.AnalysisFacesRequestSecs
	Faces             = metrics.AnalysisFaces
	FaceFiles         = metrics.AnalysisFaceFiles
	FaceCropDeletes   = metrics.AnalysisFaceCropDeletes
	FaceAvatars       = metrics.AnalysisFaceAvatars
	FaceAvatarFaces   = metrics.AnalysisFaceAvatarFaces
	FaceAvatarPeople  = metrics.AnalysisFaceAvatarPeople
	FacesMatched      = metrics.AnalysisFacesMatched
	FaceProposals     = metrics.AnalysisFaceProposals
	FacesUnmatched    = metrics.AnalysisFacesUnmatched
	FacesSamePicture  = metrics.AnalysisFacesSamePicture
	FacesRegrouped    = metrics.AnalysisFacesRegrouped
	FacesRegroupLeft  = metrics.AnalysisFacesRegroupLeft
	FacesCleaned      = metrics.AnalysisFacesCleaned
	FacesPublished    = metrics.AnalysisFacesPublished
	FacePublishQueue  = metrics.AnalysisFacePublishQueue
	KeywordRuns       = metrics.AnalysisKeywordRuns
	Keywords          = metrics.AnalysisKeywords
	DiscoveryDays     = metrics.AnalysisDiscoveryDays
	DiscoveryItems    = metrics.AnalysisDiscoveryItems
	DiscoveryCands    = metrics.AnalysisDiscoveryCandidates
	Discovered        = metrics.AnalysisDiscovered
	DiscoveryChecks   = metrics.AnalysisDiscoveryChecks
	DiscoveryChanges  = metrics.AnalysisDiscoveryChanges
	ComparedWords     = metrics.AnalysisComparedWords
	KeywordActions    = metrics.AnalysisKeywordActions
	FaceActions       = metrics.AnalysisFaceActions
	CandidatesRecv    = metrics.AnalysisCandidatesReceived
	CandidateScores   = metrics.AnalysisCandidateScores
	CandidatesPending = metrics.AnalysisCandidatesPending
	LocationRecords   = metrics.AnalysisLocationRecords
	LocationDecided   = metrics.AnalysisLocationDecided
	LocationPublished = metrics.AnalysisLocationPublished
	LocationPending   = metrics.AnalysisLocationPending
	LocationQueue     = metrics.AnalysisLocationPublishQueue
	AudienceComments  = metrics.AnalysisAudienceComments
	AudienceRolled    = metrics.AnalysisAudienceRolled
	AudienceRows      = metrics.AnalysisAudienceRows
	AudienceBytes     = metrics.AnalysisAudienceBytes
	AudienceMix       = metrics.AnalysisAudienceMix
	AudienceMixWindow = metrics.AnalysisAudienceMixWindow
	DialectLabels     = metrics.AnalysisDialectLabels
	DialectFilled     = metrics.AnalysisDialectFilled
	DialectSeconds    = metrics.AnalysisDialectLabelSeconds
	DialectModelID    = metrics.AnalysisDialectModelID
	DialectModelBytes = metrics.AnalysisDialectModelBytes
	CommentReads      = metrics.AnalysisCommentReads
	CommentCounts     = metrics.AnalysisCommentCounts
	RanksTrimmed      = metrics.AnalysisRanksTrimmed
	HeldChecked       = metrics.AnalysisHeldChecked
	HeldDropped       = metrics.AnalysisHeldDropped
	HeldPieceLate     = metrics.AnalysisHeldPieceLate
	HeldFetched       = metrics.AnalysisHeldFetched
	ReadBack          = metrics.AnalysisReadBack
	ReadChecked       = metrics.AnalysisReadChecked
	OldChecked        = metrics.AnalysisOldChecked
	OldSetAside       = metrics.AnalysisOldSetAside
	ReadLeft          = metrics.AnalysisReadLeft
	ReadPassAge       = metrics.AnalysisReadPassAge
	ReadOpenShare     = metrics.AnalysisReadOpenShare

	VectorsTexts       = metrics.AnalysisVectorsTexts
	VectorsRequests    = metrics.AnalysisVectorsRequests
	VectorsRequestSecs = metrics.AnalysisVectorsRequestSecs
	VectorsTokens      = metrics.AnalysisVectorsTokens
	VectorsCostUSD     = metrics.AnalysisVectorsCostUSD
	VectorsSpent       = metrics.AnalysisVectorsSpent
	VectorsLate        = metrics.AnalysisVectorsLate
	VectorsOlderDone   = metrics.AnalysisVectorsOlderDone
	Transcribed        = metrics.AnalysisTranscriptions
	STTDeferred        = metrics.AnalysisSTTDeferred
	TranscriptsCut     = metrics.AnalysisTranscriptsCut
	SpeechPieces       = metrics.AnalysisSpeechPieces
	KurdishVideos      = metrics.AnalysisKurdishVideos
	OutboxBacklog      = metrics.AnalysisOutboxBacklog
	Published          = metrics.AnalysisPublished
	PublishFailed      = metrics.AnalysisPublishFailed
	OutboxHeld         = metrics.AnalysisOutboxHeld
	Erasures           = metrics.AnalysisErasures
	ErasuresPending    = metrics.AnalysisErasuresWait
	ErasureAnswers     = metrics.AnalysisErasureAnswer
	ErasureUnanswered  = metrics.AnalysisErasureUnansw
	ErasureReplaced    = metrics.AnalysisErasureRepl
	WithdrawnMedia     = metrics.AnalysisWithdrawnMed
	RollupDays         = metrics.AnalysisRollupDays
)

// The portal's organisation sources (portal.client_sources.v1, D-102).
var (
	ClientSources       = metrics.AnalysisClientSources
	ClientSourcesBehind = metrics.AnalysisClientSourcesBehind
	ClientSourcesSync   = metrics.AnalysisClientSourcesSync
	// Totals, refreshed daily.
	ClientSourcesPages    = metrics.AnalysisClientSourcesPages
	ClientSourcesComments = metrics.AnalysisClientSourcesComments
	ClientSourcesUSD      = metrics.AnalysisClientSourcesUSD
	ClientSourcesDays     = metrics.AnalysisClientSourcesDays
)

// The brands the portal follows (portal.tracked_brands.v1).
var (
	BrandsRecords = metrics.AnalysisBrandsRecords
	BrandsBehind  = metrics.AnalysisBrandsBehind
	Brands        = metrics.AnalysisBrands
)

// The names the portal's organisations follow (portal.tracked_names.v1,
// D-112): counts only, never a name.
var (
	NamesRecords  = metrics.AnalysisNamesRecords
	NamesBehind   = metrics.AnalysisNamesBehind
	Names         = metrics.AnalysisNames
	NamesWarning  = metrics.AnalysisNamesWarning
	NamesComments = metrics.AnalysisNamesComments
	NamesState    = metrics.AnalysisNamesState
	NamesLoud     = metrics.AnalysisNamesLoud
	NamesReads    = metrics.AnalysisNamesReads
	NamesUsed     = metrics.AnalysisNamesUsed
	NamesWaiting  = metrics.AnalysisNamesWaiting
	// Refreshed daily.
	NamesCommon = metrics.AnalysisNamesCommon
	NamesExtra  = metrics.AnalysisNamesExtra
	NamesUSD    = metrics.AnalysisNamesUSD
)

// The portal's face actions refused, by class (contracts v1.13.0).
var FaceRefusals = metrics.AnalysisFaceRefusals
