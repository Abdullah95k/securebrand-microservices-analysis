// Package topics names the Kafka topics sb-analysis consumes and produces.
// Names get kafka.topic_prefix prepended.
package topics

// Inputs: fbs's public topics (securebrand.fb.v1), read by the Facebook
// adapter (analysis.inputs: [fb]). fbs owns and creates them.
const (
	Post          = "fb.post.v1"
	Comment       = "fb.comment.v1"
	MediaReady    = "fb.media.ready.v1"
	MediaProcessd = "fb.media.processed.v1"
	Erasure       = "fb.erasure.v1"
)

// The platform's contract (github.com/abdullah95k/securebrand-contracts,
// registry/topics.yaml): what sb-analysis reads (analysis.inputs:
// [content]) and the results it publishes. The platform creates them all.
const (
	ContentPost           = "content.post.v1"
	ContentComment        = "content.comment.v1"
	ContentMediaReady     = "content.media.ready.v1"
	ContentMediaProcessed = "content.media.processed.v1"
	ContentMediaDeleted   = "content.media.deleted.v1"
	// Every media file's record. Only the records without a value are read
	// (analysis.erasure.withdrawn_media), in a consumer group of their own.
	ContentMedia   = "content.media.v1"
	AnalysisResult = "analysis.result.v1"
	AnalysisMedia  = "analysis.media.v1"
	AnalysisAuthor = "analysis.author.v1"
	AnalysisTopic  = "analysis.topic.v1"
	// A text's vector, for ClickHouse alone; not compacted, kept 3 days
	// (contracts v1.20.0).
	AnalysisTextVectors = "analysis.text_vectors.v1"
	// Compacted, keyed by keyword ID; a tombstone when a keyword leaves
	// the list (contracts v1.3.0).
	AnalysisKeywordVariants = "analysis.keyword_variants.v1"
	// Discovery's candidates and the accounts' profiles (bios), read when
	// analysis.candidates.enabled; each candidate's score goes out
	// compacted, keyed as the candidate record (contracts v1.4.0).
	ContentAccount         = "content.account.v1"
	DiscoveryCandidate     = "discovery.candidate.v1"
	AnalysisCandidateScore = "analysis.candidate_score.v1"
	// Discovered search terms (REQ-027): an active term's record,
	// compacted, keyed by keyword ID; a tombstone when it stops being
	// active (contracts v1.7.0).
	AnalysisDiscoveredKeywords = "analysis.discovered_keywords.v1"
	// The pins and blocks a person set on discovered terms (contracts
	// v1.10.0), compacted, keyed kwo:<n>: each again when lifted.
	AnalysisKeywordOverrides = "analysis.keyword_overrides.v1"
	// What a person does on the portal's keywords page (contracts v1.10.0):
	// add, pin, unpin, block, unblock, remove; kept for good, keyed by the
	// action ID. Read by its own consumer group
	// (analysis.keywords.discover.actions.consumer_group).
	PortalKeywordActions = "portal.keyword_actions.v1"
	PortalFaceActions    = "portal.face_actions.v1"
	// Each portal organisation's whole current set of pages (contracts
	// v1.13.0, owner D-102), compacted, one partition, keyed by the
	// organisation's ID. Read by its own consumer group
	// (analysis.client_sources.consumer_group) when
	// analysis.client_sources.enabled; never logged.
	PortalClientSources = "portal.client_sources.v1"
	// The answer to each organisation's records (contracts v1.13.0),
	// compacted, keyed by the organisation's ID: the record held, stored
	// or applied or closed, the latest record passed over; counts only.
	AnalysisClientSourcesApplied = "analysis.client_sources_applied.v1"
	// What was done with each portal face action (contracts v1.13.0),
	// compacted, keyed by the action's ID: applied, or refused with a
	// class; its first outcome, sent again unchanged. No names, no text.
	AnalysisFaceActionOutcomes = "analysis.face_action_outcomes.v1"
	// What became of each portal keyword action (contracts v1.17.0),
	// compacted, keyed by the action's ID: applied, unchanged or refused
	// with a class; its first outcome, sent again unchanged. Published when
	// analysis.keywords.discover.actions.outcomes.
	AnalysisKeywordActionOutcomes = "analysis.keyword_action_outcomes.v1"
	// The brands the portal follows and the entity each is (contracts
	// v1.17.0), both compacted, one partition, keyed by the brand's random
	// reference; a tombstone ends both. Read by its own consumer group
	// (analysis.tracked_brands.consumer_group) and answered when
	// analysis.tracked_brands.enabled; no name is ever logged, and no entity
	// ID beside a reference.
	PortalTrackedBrands          = "portal.tracked_brands.v1"
	AnalysisTrackedBrandEntities = "analysis.tracked_brand_entities.v1"
	// The names the portal's organisations follow, as one list over all of
	// them (contracts v1.16.0, owner D-112), compacted, one partition, one
	// key (TrackedNamesKey). Read by its own consumer group
	// (analysis.tracked_names.consumer_group) when
	// analysis.tracked_names.enabled; no name is ever logged.
	PortalTrackedNames = "portal.tracked_names.v1"
	TrackedNamesKey    = "all"
	// The posts' and comments' counts (key: the post ID); the comments'
	// rank them among their post's comments, when
	// analysis.comments.metrics_topic (owner D-093).
	ContentMetrics = "content.metrics.v1"
	// A person's request to have their personal data deleted (contracts
	// v1.8.0, the owner's D-098): compacted, keyed by the subject, kept
	// for good. Read by its own consumer group
	// (analysis.erasure.consumer_group).
	LifecycleErasure = "lifecycle.erasure.v1"
	// Our answer to each of those requests (contracts v1.15.0), compacted,
	// keyed "<request_id>:analysis": done, nothing held, or refused. Sent in
	// analysis.erasure.mode "apply" only, once everything is finished. It
	// never names the subject.
	LifecycleErasureOutcomes = "lifecycle.erasure_outcomes.v1"
	// Faces (REQ-028, contracts v1.9.0), all compacted: the faces of each
	// media item (key: the media ID), the unknown groups (fg:<N>), the
	// known people (person:<n>; a tombstone when erased) and the proposals
	// a person decides (prop:<n>). Published when analysis.faces.enabled.
	AnalysisMediaFaces    = "analysis.media_faces.v1"
	AnalysisFaceGroups    = "analysis.face_groups.v1"
	AnalysisPersons       = "analysis.persons.v1"
	AnalysisFaceProposals = "analysis.face_proposals.v1"
	// Where accounts are from (owner D-101, contracts v1.12.0), compacted
	// and keyed by the account ID; a tombstone when an account is erased.
	// Published when analysis.location.enabled.
	AnalysisAccountLocation = "analysis.account_location.v1"
	// Who comments on an account's posts, by country and language (owner
	// D-101, L5b), compacted and keyed by the account ID; a tombstone when
	// an account is erased or had no comments in the window. Published when
	// analysis.audience.mix.enabled.
	AnalysisAudienceMix = "analysis.audience_mix.v1"
)
