package metrics

// The analysis's own metrics (sb_analysis_*); internal/ametrics re-exports
// them.

import "github.com/prometheus/client_golang/prometheus"

func analysisCounter(name, help string, labels ...string) *prometheus.CounterVec {
	return counterVec(name, help, labels...)
}

func analysisGaugeVec(name, help string, labels ...string) *prometheus.GaugeVec {
	return gaugeVec(name, help, labels...)
}

func analysisGauge(name, help string) prometheus.Gauge { return gauge(name, help) }

func analysisHist(name, help string, buckets []float64, labels ...string) *prometheus.HistogramVec {
	return histVec(name, help, buckets, labels...)
}

var (
	// Ingest.
	AnalysisIngested          = analysisCounter("items_ingested_total", "Items ingested by platform, kind and outcome (new, edited, unchanged, skipped, deleted, redacted, suppressed; new_files: the same text with other pictures or videos in its record, not read again; adopted: analysed from fb.*, its first contract version published without a new AI call; not_sampled: a new comment in none of the groups read (brand, hot, top or the sample of analysis.comments.sample_share), counted and held unread while analysis.comments.always_top is set, else not stored; stale: a contract copy at or below the stored envelope.version, ignored).", "platform", "outcome")
	AnalysisUndecodable       = analysisCounter("records_undecodable_total", "Input records that could not be decoded.", "topic")
	AnalysisTombstones        = analysisCounter("tombstones_skipped_total", "Input records with no value (a tombstone: the collector withdrew the record's key), skipped.", "topic")
	AnalysisIngestPaused      = analysisGauge("ingest_paused", "1 while new comments wait in Kafka because the analysis queue is full (analysis.backpressure); posts keep flowing.")
	AnalysisCommentsHolding   = analysisGauge("comments_holding", "1 while the analysis queue is full and old comments of the sample are held unread instead of queued (analysis.backpressure.hold_comments).")
	AnalysisNamedEntities     = analysisCounter("named_entities_total", "Names of our list found by code in the texts of published results (named_entities), by platform and type.", "platform", "type")
	AnalysisCommentsLight     = analysisCounter("comments_light_total", "New comments of a page that is followed lightly, by platform and what was taken (top, newest); one sent again while unread counts again.", "platform", "selection")
	AnalysisCommentsLeftOut   = analysisCounter("comments_left_out_total", "Comments of the sample held unread because the queue was full, by platform; one sent again counts again (sb-analysis stats counts each once).", "platform")
	AnalysisIngestPostsPaused = analysisGauge("ingest_posts_paused", "1 while new posts wait in Kafka too, the queue being at its much higher post cap (analysis.backpressure.max_queue_posts), or max_waiting_posts posts waiting here.")
	AnalysisIngestRecords     = analysisCounter("ingest_records_total", "Records read from the input topics and stored, by reader: all, or first and comments (analysis.ingest.comments_apart).", "part")
	AnalysisIngestStore       = analysisCounter("ingest_store_seconds_total", "Seconds each reader of the input topics was storing; close to 1 a second means it can't take more.", "part")
	AnalysisIngestRetries     = analysisCounter("ingest_retries_total", "Shares of a batch (analysis.ingest.comment_workers) that could not be stored and were tried again 2 seconds later, by reader.", "part")
	AnalysisIngestDelay       = analysisGaugeVec("ingest_delay_seconds", "Age of the oldest record in the batch each reader of the input topics stores now.", "part")
	AnalysisCommentTopsWait   = analysisCounter("comment_tops_waiting_total", "Old comments among their post's top ones left unread because the queue was full (analysis.backpressure.hold_old_top), by platform; counted each time the post is ranked.", "platform")
	AnalysisPostsWaiting      = analysisGauge("posts_waiting", "Posts waiting for analysis, whatever their route (set with analysis.backpressure.max_waiting_posts).")

	// Analysis.
	AnalysisAnalyzed       = analysisCounter("items_analyzed_total", "Items with a stored analysis, by route, model and outcome (written, stale, duplicate).", "route", "model", "outcome")
	AnalysisItemsFailed    = analysisCounter("items_failed_total", "Items not analysed by a request, by route and reason (missing, invalid, refused, error).", "route", "reason")
	AnalysisRequests       = analysisCounter("provider_requests_total", "Provider requests by provider, model, lane and outcome.", "provider", "model", "lane", "outcome")
	AnalysisRequestSecs    = analysisHist("provider_request_seconds", "Real-time provider request latency.", prometheus.ExponentialBuckets(0.25, 2, 10), "provider", "model")
	AnalysisTokens         = analysisCounter("tokens_total", "Tokens by model, route and kind (input, output, cache_read, cache_write).", "model", "route", "kind")
	AnalysisCostUSD        = analysisCounter("cost_usd_total", "Spend in USD at list prices, by model and route.", "model", "route")
	AnalysisFallbacks      = analysisCounter("fallback_total", "Requests served by a route's fallback provider.", "route")
	AnalysisRepairs        = analysisCounter("output_repairs_total", "Values validation had to fix or drop (invalid_topic, private_person, fixed_value, duplicate_item, unexpected_item, cut_name: a name beyond the most kept, cut_listed_name: one of them on our list; for images and videos dropped_*: a screenshot's or news card's value that failed a check).", "route", "kind")
	AnalysisRefusals       = analysisCounter("refusals_total", "Requests the model refused.", "route", "model")
	AnalysisRateFallback   = analysisCounter("rate_limit_fallback_total", "Requests limited per process because Valkey, which shares the limit, was unreachable.", "provider")
	AnalysisFollowUps      = analysisCounter("follow_ups_total", "Items queued for escalation or audit.", "route")
	AnalysisToppedUp       = analysisCounter("items_topped_up_total", "Batch items claimed to fill their thread's request (analysis.batch.top_up_items).", "route")
	AnalysisReadWithMedia  = analysisCounter("read_with_media_total", "With analysis.media_context: readings of posts and comments by what they were given of the post's pictures and videos (with: at least one that was read before; without: none).", "platform", "kind", "media")
	AnalysisPostWaits      = analysisCounter("post_media_waits_total", "Posts and their pictures and videos (analysis.media_context), by what became of the wait. Of new posts that are whole: ready (at least one file was read), unread (none of its files could be), none (it has none). Of those read at the limit without being whole: missing (a file it names never came, and its collector didn't say that it won't), rest (its own page never came), unfinished (its files came and weren't read in time), none (it has none). Of posts read without them or without a text of their own: read_again and first_read (queued now that the files were read), same (the files add nothing), too_late (they didn't come in time), no_files (none was ever announced).", "platform", "outcome")
	AnalysisPostsWaitMedia = analysisGaugeVec("posts_waiting_for_media", "Posts waiting for their pictures and videos, by kind (first: not read yet; no_text: without a text of their own; late: read without them).", "kind")
	AnalysisDeduplicated   = analysisCounter("items_deduplicated_total", "Items that shared the answer of an identical item of the same thread and parent (not sent to the model).", "route")
	AnalysisDeadLetters    = analysisGauge("dead_letters", "Items given up after max attempts (analysis.dead_letters), waiting for replay-failed.")

	// Queue and budget.
	AnalysisQueueDepth    = analysisGaugeVec("queue_depth", "Queued items by lane and route.", "lane", "route")
	AnalysisQueueAge      = analysisGaugeVec("queue_oldest_seconds", "Age of the oldest queued item by lane and route.", "lane", "route")
	AnalysisSpentToday    = analysisGauge("spent_today_usd", "Spend today (analysis.timezone), actual where known, estimated in flight.")
	AnalysisBudgetUSD     = analysisGauge("budget_daily_usd", "Daily budget (0 = none).")
	AnalysisOldLineToday  = analysisGauge("old_line_today_usd", "Spend today of the line for old text (analysis.history.line), which isn't in spent_today_usd.")
	AnalysisOldLineLeft   = analysisGauge("old_line_left_usd", "What is left of the total of the line for old text (0: spent, or off).")
	AnalysisFullLineToday = analysisGauge("full_line_today_usd", "Spend today of the line for the old comments of the set read in full (analysis.comments.full.line), which isn't in spent_today_usd.")
	AnalysisFullLineLeft  = analysisGauge("full_line_left_usd", "What is left of the total of that line (0: spent, or off).")
	AnalysisFullWaiting   = analysisGaugeVec("full_read_waiting", "Old comments of the set read in full that wait: aside (set aside, not in the queue yet) and queued (for the set's own money).", "where")
	AnalysisFullQueued    = analysisCounter("full_read_queued_total", "Old comments of the set read in full put in the queue for the set's own money, by where they were (aside: set aside unread; queue: far back in the queue; clickhouse: not here any more).", "from")
	AnalysisBudgetPaused  = analysisGauge("budget_paused", "1 while the daily budget holds paid work back (urgent items too unless analysis.budget.urgent_exempt).")
	AnalysisBudgetHeld    = analysisCounter("budget_held_items_total", "Batch items a round claimed and gave back because the route's or the day's cap was reached.", "route")
	AnalysisOpenBatches   = analysisGauge("open_batches", "Provider batches in progress.")
	// The batch collector's liveness: when a poll last ran, and when a
	// batch was last collected (Unix seconds).
	AnalysisBatchLastPoll    = analysisGauge("batch_last_poll_timestamp_seconds", "When the batch collector last polled (Unix seconds).")
	AnalysisBatchLastCollect = analysisGauge("batch_last_collect_timestamp_seconds", "When a finished provider batch was last collected (Unix seconds).")
	AnalysisBatchUnanswered  = analysisGaugeVec("batch_unanswered", "1 while the route's text batches come back without a single answer, all requests failing for one reason: its batches pause, and no text loses a try. 0 once a batch is answered again.", "route")
	AnalysisProviderNoCredit = analysisGaugeVec("provider_no_credit_timestamp_seconds", "When the provider last refused a paid request because the account's credit, or its spending limit, is used up (Unix seconds). It is asked again every 5 minutes; until it takes a request, everything it would read waits, without losing a try.", "provider")

	// Readings from before this database began (analysis.past_readings).
	AnalysisPastTaken         = analysisCounter("past_readings_total", "Posts and comments that waited for the AI and had a past reading of the same input, by kind (post, comment) and outcome (taken: stored without a request; stale: changed or read meanwhile).", "kind", "outcome")
	AnalysisPastWaiting       = analysisGaugeVec("past_readings_waiting", "At the last sweep, the posts and comments that wait to be read for the first time, by kind and by the past reading held for them (same: it can be taken; changed: of another text; other: with other questions or another model; none).", "kind", "reading")
	AnalysisTopics            = analysisGaugeVec("topics", "Topics by state (listed: on the list that every request carries; resting: off it until enough new texts propose them; little_used: listed ones that few texts carried, which analysis.topics.rest would take off).", "state")
	AnalysisCandidatesWaiting = analysisGaugeVec("candidates_waiting", "Names (entities) and topics that were seen often enough and wait for the curation to decide them, by list.", "list")

	// Media.
	AnalysisMedia             = analysisCounter("media_total", "Media jobs by kind and outcome (analyzed, reused, reused_list: the reading of the same picture in another size, media.list_pictures, skipped, failed_retry, failed_permanent; waiting_for_post: put back until its post is stored; waiting_for_choice: a picture on a comment put back until its comment is chosen for reading or media.chosen_comments.wait is over; comment_not_chosen: it wasn't, and the picture is acknowledged unread; comment_chosen_late: it was, after that, with the file deleted already; waiting_for_account: an account's picture put back until its first post is stored or monitored_wait is over; history_waits: an old post's file put back for an hour, history's share of the cap being used; history_marked: an old post's file, looked at for the first time and put behind the new ones; batched: an old post's picture or video put into a batch; batch_failed: its batch gave no usable answer, and it goes alone in real time; waiting_for_twin: put back while the same file is being read or in a batch; batches_full: put back while media.batch.max_open batches are open; waiting_for_video: a cover put back until its post's video takes it along (media.video.with_cover); read_with_video: a cover read in its video's request; batch_not_written: put back because the batch's file couldn't be written; provider_unavailable: the provider's circuit was open, put back without a try; no_credit: the provider's account has no credit left, put back without a try; storage_unavailable: the object storage didn't answer, put back without a try; unknown_format: an image in a known format not read yet (HEIC, AVIF...), put back for 6 h without a try; no_location: an announcement without a bucket or key, not queued).", "kind", "outcome")
	AnalysisMediaPagePictures = analysisCounter("media_page_pictures_total", "Pages' own profile pictures and banners, and files that posts wait for, with analysis.media.pages_first on: moved_up (it waited among the commenters' pictures, and its account's first post is stored now), taken (claimed before every other file; with analysis.media_context.wait also the files that a client's post, or one that has waited long, is waiting for).", "event")
	AnalysisScreenshots       = analysisCounter("screenshots_total", "Customers' screenshots found in images and videos, by kind.", "kind")
	AnalysisNewsCards         = analysisCounter("news_cards_total", "News and quote cards found in images and videos, by kind.", "kind")
	AnalysisMediaAtRisk       = analysisGauge("media_ttl_at_risk", "Pending media jobs within 6h of deletion.")
	AnalysisMediaAtRiskNew    = analysisGauge("media_ttl_at_risk_new", "Of them, the files of posts and comments not marked as old, and followed pages' own pictures: what is meant to be read.")
	AnalysisMediaAtRiskOwn    = analysisGauge("media_ttl_at_risk_accounts", "Of them, other accounts' own pictures, nearly all commenters': they come after every file of a post or comment.")
	AnalysisMediaPending      = analysisGaugeVec("media_pending", "Media jobs waiting to be analysed, by type (image, video); not the pictures in a batch.", "type")
	// Old posts' pictures through the provider's batch API (analysis.media.batch).
	AnalysisMediaBatches = analysisGauge("media_batches_open", "Batches of old posts' pictures sent and not collected yet.")
	AnalysisMediaInBatch = analysisGauge("media_in_batch", "Old posts' pictures in a batch, sent or being filled.")
	// QR codes in images and videos (D-109).
	AnalysisFBResults = analysisCounter("facebook_media_results_total", "Results of the files fbs announces on its own topic, looked at for analysis.media.v1 (analysis.media.facebook_results), by outcome (sent; left out: no_file_id, no_owner_id, no_account, not_followed: the picture of an account that isn't followed, erased).", "outcome")
	AnalysisFBWaiting = analysisGaugeVec("facebook_media_results_waiting", "Stored results of the files fbs announces on its own topic that facebook_results.publish_stored has not looked at, by kind of file, while facebook_results.publish is on.", "kind")
	AnalysisQRFiles   = analysisCounter("qr_files_total", "Images and videos looked at for QR codes, by outcome (found; none; gave_up: too much in the picture that looks like a code, or out of time; failed: the reader or a frame failed). The analysis goes on in every case.", "outcome")
	AnalysisQRCodes   = analysisCounter("qr_codes_total", "QR codes read in images and videos, by kind (link, phone, payment, wifi, other).", "kind")
	// A second model reading a sample of the images (D-108).
	AnalysisMediaComparisons  = analysisCounter("media_comparisons_total", "Images in the sample a second model reads too (D-108), by outcome (ok; invalid, cut_short, refused or timeout: kept as that; busy: left out, the model was reading another; full: max_images reached; not_kept: the sample filled up or the image's analysis went meanwhile; error: the server or the database failed; stopped: shutting down). The image's own result is stored before, in every case.", "outcome")
	AnalysisSpeechComparisons = analysisCounter("speech_comparisons_total", "Videos today's speech model found speech in, as candidates for a second one to hear too (analysis.media.video.compare), by outcome (ok: both texts kept; failed, timeout: kept as that; not_suitable: too long for a person to listen to, or no link to its post; account_full: enough of its account; kind_full: the last places are for longer videos or a loud background; busy: left out, the model was hearing another; behind: left out, videos wait for today's model; over: all videos done, or the time is up; unreachable: no answer from the second model's server; not_kept: the video's analysis went meanwhile; error; stopped: shutting down). The video's own result is stored before, in every case.", "outcome")
	// Embeddings (D-086).
	AnalysisEmbedded     = analysisCounter("embeddings_total", "Analysed items through the embed role, by outcome (embedded; empty: no text left, dropped; failed: the embedding request failed, put back; deferred: the budget is reached, put back).", "outcome")
	AnalysisEmbedPending = analysisGauge("embed_pending", "Analysed items waiting to be embedded; without the old ones while analysis.embed.skip_old leaves them out.")
	AnalysisEmbedOld     = analysisGauge("embed_old", "Old items (analysis.history) analysed and without an embedding: behind the new ones, or left out for now (analysis.embed.skip_old).")
	AnalysisEmbedSecs    = analysisHist("embed_request_seconds", "Embedding server request latency, per batch.", prometheus.ExponentialBuckets(0.05, 2, 12))

	// Faces (REQ-028).
	AnalysisFacesRequests    = analysisCounter("face_requests_total", "Requests to the face server by outcome (ok; unreadable: an image it can't read; refused: too large or a setting out of range; error: failed, may pass on a retry).", "outcome")
	AnalysisFacesRequestSecs = analysisHist("face_request_seconds", "Face server request latency, per image.", prometheus.ExponentialBuckets(0.01, 2, 12))
	AnalysisFaces            = analysisCounter("faces_total", "Faces the face server found, by outcome (kept; small, turned, over_limit, blurred: found but not kept; duplicate: kept by the server in a video frame, but the same person's better face from another frame is kept instead).", "outcome")
	AnalysisFaceFiles        = analysisCounter("face_files_total", "Files the media worker looked at for faces, by outcome (checked: sent and kept; reused: the same file looked at before; unreadable: the server can't read it; refused: the server refused it; unavailable: the server or the crops' bucket failed, the file comes back; missed: near its deadline, analysed without its faces).", "outcome")
	AnalysisFacesMatched     = analysisCounter("faces_matched_total", "Faces matched (F3), by their group (joined: an unknown group; new: a new one) and person (linked: to a known person, auto_link on; possible: a possible match proposed; none).", "group", "person")
	AnalysisFaceProposals    = analysisCounter("face_proposals_total", "Proposals for a person to decide, by kind (merge: two unknown groups alike; possible_match: a face or group like a known person).", "kind")
	AnalysisFacesUnmatched   = analysisGauge("faces_unmatched", "Stored faces waiting for their group and person.")
	AnalysisFacesRegrouped   = analysisCounter("faces_regrouped_total", "Faces of a regrouping (analysis.faces.match.regroup): released (waiting for the matcher again), back (put back in the group they were in), kept (not put back: a person's hand was on them or their group since).", "outcome")
	AnalysisFacesRegroupLeft = analysisGauge("faces_regroup_left", "Faces in the unknown groups a regrouping, or putting one back, has still to do.")
	AnalysisFacesCleaned     = analysisCounter("faces_cleaned_total", "Faces of the groups linked to a named person, by what a clean-up (analysis.faces.match.clean) did with them (middle, near, decided: they stay, in the group's middle, like it, or because our team decided about that one face; left: waiting for the matcher again; alone: in a group left as it is; unsuggested: elsewhere, no longer the person's possible match; back, kept: put back by clean_back, or not, as a person's hand was on them since).", "outcome")
	AnalysisFacesSamePicture = analysisCounter("faces_same_picture_total", "Faces kept out of an unknown group they qualified for because it holds another face of their own picture: almost always two people, so a measure of how often the other joins are wrong.")
	AnalysisFacesPublished   = analysisCounter("faces_published_total", "Face records written to the outbox, by topic (person, group, proposal, media; tombstone: a record whose row is gone, such as an erased person; tombstone_again: the same one sent a second time).", "topic")
	AnalysisFacePublishQueue = analysisGauge("face_publish_queue", "Changed persons, groups and proposals waiting for the publish job (counted once per change).")
	AnalysisFaceAvatars      = analysisCounter("face_avatars_total", "Commenters' profile pictures (D-097) by outcome (checked: sent for faces within the day's cap; reused: the same picture looked at before, no cap used; capped: over analysis.faces.avatar_daily_cap, waits for the next day; dropped: over the cap near its deadline, acknowledged without its faces; later: one the cap isn't for first, waits up to a day; left_out: such a one near its deadline, acknowledged without its faces (analysis.faces.avatar_first); held: faces are on in the settings but could not be set up at start, waits).", "outcome")
	AnalysisFaceAvatarFaces  = analysisCounter("face_avatar_faces_total", "Commenters' profile pictures checked, by whether a face was kept (kept, none).", "face")
	AnalysisFaceAvatarPeople = analysisCounter("face_avatar_people_total", "Commenters whose picture was checked, dropped or left out, with analysis.faces.avatar_first on, once per picture: why it goes first (named: a person our team named; followed: in a client's list; unknown: no comment of it here, so it may be a new page; often: enough comments, or on enough pages; other: it doesn't), and its comments (0, 1, 2, 3-4, 5-9, 10+) and pages (0, 1, 2, 3+).", "group", "comments", "pages")
	AnalysisFaceCropDeletes  = analysisCounter("face_crop_deletes_total", "Face crops deleted from the bucket after an erasure, by outcome (deleted; failed: tried again later).", "outcome")
	// Keyword variants (the owner, 20 Dec 2026).
	AnalysisKeywordRuns = analysisCounter("keyword_runs_total", "Keywords run through the variants model, by outcome (expanded; failed: request failed or keyword missing from the answer, tried again later).", "outcome")
	AnalysisKeywords    = analysisGaugeVec("keywords", "Keywords of the owner's list, by state (listed; pending: listed and still to run).", "state")
	// The keyword list that grows (REQ-027).
	AnalysisDiscoveryDays       = analysisCounter("keyword_discovery_days_total", "Days counted by the keyword discovery, by outcome (counted; failed: tried again at the next pass).", "outcome")
	AnalysisDiscoveryItems      = analysisCounter("keyword_discovery_items_total", "Items read by the keyword discovery's daily count, by kind (all; matched: matched to a keyword group).", "kind")
	AnalysisDiscoveryCandidates = analysisCounter("keyword_candidates_total", "Discovered keyword candidates written, by source (hashtag, phrase, rising, entity) and outcome (added; refreshed: evidence of a term already there).", "source", "outcome")
	AnalysisDiscovered          = analysisGaugeVec("discovered_keywords", "Discovered keywords, by state (candidate, accepted, active, rejected, expired, blocked).", "state")
	AnalysisDiscoveryChecks     = analysisCounter("keyword_checks_total", "Discovered keywords checked by the model, by outcome (accepted; moved: accepted in another group; rejected; skipped: left out of the answer, asked again later; failed: the request failed; deferred: budget reached or provider down, asked at the next pass).", "outcome")
	AnalysisComparedWords       = analysisGaugeVec("compared_search_words", "Search words in the last comparison with posts from abroad, by kind (term: a discovered one; variant) and count (compared; everyday: the rule calls it an everyday word).", "kind", "count")
	AnalysisDiscoveryChanges    = analysisCounter("discovered_keyword_changes_total", "Lifecycle changes of discovered keywords, by change (activated; deactivated: stopped being active; expired; blocked; published: a record on analysis.discovered_keywords.v1; withdrawn: a tombstone there; overrides: a pin or block set or lifted, on analysis.keyword_overrides.v1).", "change")
	AnalysisKeywordActions      = analysisCounter("keyword_actions_total", "The portal's keyword actions (portal.keyword_actions.v1), by action (add, pin, unpin, block, unblock, remove) and outcome (invalid, for both: a record that fails the contract, passed over; applied; unchanged: already so; replayed: kept before; stale: a later action on the term came first; refused_organisation, refused_listed, refused_blocked, refused_unknown_keyword, refused_unknown_group, refused_invalid_term).", "action", "outcome")
	AnalysisFaceActions         = analysisCounter("face_actions_total", "The portal's face actions (portal.face_actions.v1), by action (link, define, merge_groups, merge_persons, move, not_a_face, unlink, accept, reject, undo) and outcome (invalid, for both: a record that fails the contract, passed over; applied; replayed: kept or refused before; refused: against the rules, such as a face outside the entity's media or a group linked already; invalid_id: a proposal ID that isn't prop:<n>).", "action", "outcome")
	AnalysisFaceRefusals        = analysisCounter("face_action_refusals_total", "The portal's face actions refused, by class as answered on analysis.face_action_outcomes.v1 (out_of_scope, not_found, proposal_not_open, not_allowed, invalid, conflict); counted when first decided.", "reason")
	AnalysisTranscriptions      = analysisCounter("transcriptions_total", "Speech-to-text calls by provider and outcome (ok, error; unavailable: no server reachable, the video comes back later without losing a try; frames_only: no slot or server near the video's deadline, analysed from its frames alone).", "provider", "outcome")
	AnalysisSTTDeferred         = analysisCounter("stt_deferred_total", "Videos put back for later because speech-to-text was busy (analysis.media.video.stt_concurrency) or no server could be reached.")
	AnalysisTranscriptsCut      = analysisCounter("transcripts_cut_total", "Transcripts in which the speech model repeated itself and the repeats were cut (analysis.media.video.stt_max_repeats), by speech model.", "model")
	AnalysisSpeechPieces        = analysisCounter("speech_pieces_total", "Pieces of sound for a speech model that takes only so much at a time (analysis.media.video.stt_split_seconds), of the videos transcribed, by speech model and outcome (sent; skipped: silent, or too short for a word; at_limit: of those sent, whose text reached the limit and probably breaks off).", "model", "outcome")
	AnalysisKurdishVideos       = analysisCounter("kurdish_videos_total", "Videos without captions whose speech is probably Kurdish, which no speech model here knows, by what says so (post: its text; account: its latest posts) and outcome (transcribed: as if it were Arabic; no_transcript: left empty, as analysis.media.video.skip_kurdish does).", "by", "outcome")

	// Candidate scores (the owner, 20 Dec 2026).
	AnalysisCandidatesReceived = analysisCounter("candidates_received_total", "Candidate scores' inputs stored by ingest, by kind (candidate: a new or changed discovery.candidate.v1 record; account: a content.account.v1 profile).", "kind")
	AnalysisCandidateScores    = analysisCounter("candidate_scores_total", "Candidates scored, by outcome (published: a new score on analysis.candidate_score.v1; unchanged: the same as the last one, not sent again; undecodable: a stored record that could not be read).", "outcome")
	AnalysisCandidatesPending  = analysisGauge("candidates_pending", "Candidates waiting to be scored (a new record or profile).")

	// Account location (owner D-101).
	AnalysisLocationRecords      = analysisCounter("location_records_total", "Accounts' own records (content.account.v1) read for where they say they are, by outcome (read; stored: written, the same record again included; undecodable: passed over).", "outcome")
	AnalysisLocationDecided      = analysisCounter("location_decided_total", "Accounts whose location was decided, by outcome (known: a country; unknown: none; changed: different from the last decision, queued to publish).", "outcome")
	AnalysisLocationPublished    = analysisCounter("location_published_total", "Account locations written to the outbox (analysis.account_location.v1), by outcome (record; tombstone: an erased account, an ID that isn't an account, or one withdrawn in public mode; unchanged: the same as the last one, not sent again).", "outcome")
	AnalysisLocationPending      = analysisGauge("location_decide_pending", "Accounts with a new or changed record or name waiting for the decision job.")
	AnalysisLocationPublishQueue = analysisGauge("location_publish_queue", "Decided accounts waiting for the publish job (counted once per change).")

	// Who comments on whose posts (owner D-101, L5a).
	AnalysisAudienceComments = analysisCounter("audience_comments_total", "Comment records for the comment network, by outcome (counted: a row added; repeated: counted before; old: published before analysis.audience.keep_days, not counted).", "outcome")
	AnalysisAudienceRolled   = analysisCounter("audience_rolled_total", "Comment network rows older than analysis.audience.keep_days moved into the monthly totals.")
	AnalysisAudienceRows     = analysisGaugeVec("audience_rows", "Comment network rows, by table (comments: one per comment; monthly: per month, post's account and commenter; accounts: numbered accounts). Postgres's estimates.", "table")
	AnalysisAudienceBytes    = analysisGauge("audience_bytes", "Disk used by the comment network's tables, indexes included.")
	// Who comments on an account's posts, by country and language (L5b).
	AnalysisAudienceMix       = analysisCounter("audience_mix_total", "Accounts' audience mixes worked out (analysis.audience_mix.v1), by outcome (record: written to the outbox; unchanged: the same as the last one, not sent again; tombstone: no comments in the window; skipped: not an account ID).", "outcome")
	AnalysisAudienceMixWindow = analysisGauge("audience_mix_window_end_seconds", "The end of the last window whose audience mixes are all worked out (Unix seconds): the start of an Iraq day.")
	// The local language and dialect detector at ingest (D-101 L2b).
	AnalysisDialectLabels       = analysisCounter("dialect_labels_total", "Comment records labelled by the local detector, by label (an Arabic dialect, other_arabic, ar: Arabic whose dialect isn't known, ckb, kmr, fa, tr, en, other, none: no words to tell).", "value")
	AnalysisDialectFilled       = analysisCounter("dialect_filled_total", "Comment network rows counted before without a label that got one when the comment was read again.")
	AnalysisDialectLabelSeconds = analysisCounter("dialect_label_seconds_total", "Time spent labelling comments' texts (divided by dialect_labels_total: the time a label).")
	AnalysisDialectModelID      = analysisGauge("dialect_model_id", "The kept dialect model the ingest role labels with (analysis.dialect_models); 0: none, so languages by their letters only.")
	AnalysisClientSources       = analysisCounter("client_sources_records_total", "The portal's organisation records (portal.client_sources.v1), by outcome (stored: kept, applying off; applied; closed; repeated: the record held already; invalid: failed the contract, passed over, the organisation's last good set kept; unanswered: invalid with no organisation or record to name, so no acknowledgement).", "outcome")
	AnalysisClientSourcesBehind = analysisGauge("client_sources_behind", "Records of portal.client_sources.v1 not yet applied, from the last fetch.")
	AnalysisClientSourcesSync   = analysisCounter("client_sources_syncs_total", "Times the apply switch (analysis.client_sources.apply) was found turned at start, and every organisation's set applied or removed again.")
	AnalysisDialectModelBytes   = analysisGauge("dialect_model_bytes", "Memory taken by the loaded dialect model's n-gram buckets.")

	// The portal's sets totals, refreshed daily (D-102): no organisation in the labels.
	AnalysisClientSourcesPages    = analysisGauge("client_sources_pages", "Pages the portal's organisations list now (a page listed by several counts once), refreshed daily.")
	AnalysisClientSourcesComments = analysisGauge("client_sources_comments_per_day", "Comments a day on the pages the portal's organisations list, averaged over the whole days of the last 30 the comment network covers (client_sources_comment_days), from the comment network (every comment, read or not), refreshed daily; NaN while it covers none.")
	AnalysisClientSourcesUSD      = analysisGauge("client_sources_est_usd_per_day", "The estimated AI cost a day of reading every post and comment of the pages the portal's organisations list, at real-time prices (the last 7 days' real-time cost per item for each route, else twice the batch figure), refreshed daily; posts only while client_sources_comment_days is 0.")
	AnalysisClientSourcesDays     = analysisGauge("client_sources_comment_days", "The whole days of the last 30 the comment network covers, which client_sources_comments_per_day is averaged over; 0: comments not measured yet.")

	// The brands the portal follows (portal.tracked_brands.v1): never a name.
	AnalysisBrandsRecords = analysisCounter("tracked_brands_records_total", "Records of portal.tracked_brands.v1, by outcome (linked, under_review, refused: the brand's state now; forgotten: a tombstone; repeated: the record held already; older: not newer than the one held, passed over; invalid: failed the contract, refused, or passed over where a good one is held; unanswered: named no brand or event).", "outcome")
	AnalysisBrandsBehind  = analysisGauge("tracked_brands_behind", "Records of portal.tracked_brands.v1 not yet stored, from the last fetch.")
	AnalysisBrands        = analysisGaugeVec("tracked_brands", "Brands the portal follows, by state (linked: has its entity ID; under_review: our team decides; refused), refreshed every minute.", "state")

	// The names the portal's organisations follow (D-112): never a name.
	AnalysisNamesRecords  = analysisCounter("tracked_names_records_total", "Records of portal.tracked_names.v1, by outcome (stored: the set held now; repeated: the set held already; older: not newer than the set held, passed over; invalid: failed the contract or had no value, passed over, the last good set kept).", "outcome")
	AnalysisNamesBehind   = analysisGauge("tracked_names_behind", "Records of portal.tracked_names.v1 not yet stored, from the last fetch.")
	AnalysisNames         = analysisGauge("tracked_names", "Names in the set held (0: none, or no set yet).")
	AnalysisNamesWarning  = analysisGaugeVec("tracked_names_warning", "1 while the set held looks like a fault in the portal, by kind (empty: no name in it; halved: for a day after it came, it lost more than half of the names before it).", "kind")
	AnalysisNamesComments = analysisCounter("tracked_names_comments_total", "Comments seen for the first time, by what looking for the set's names found (looked: looked through; named: held one; extra: held one and nothing else had them read).", "outcome")
	AnalysisNamesState    = analysisGaugeVec("tracked_names_state", "Names in the set held, by state (new: too few comments counted yet to judge it, not read; trial: read, not 7 whole days counted yet; over: held back, in more than 1% of all comments before it passed; passed: read; released, held: a person's choice). Without analysis.tracked_names.apply: what would be.", "state")
	AnalysisNamesLoud     = analysisGauge("tracked_names_loud", "Names that passed and are in more than 1% of a day's comments (today's once 10,000 are counted, else yesterday's): still read.")
	AnalysisNamesReads    = analysisCounter("tracked_names_reads_total", "Comments read only because they hold a name of the set (analysis.tracked_names.apply), by kind (new: as they came; held: later, from those held unread).", "kind")
	AnalysisNamesUsed     = analysisGauge("tracked_names_limit_used", "The part of today's limit (analysis.tracked_names.daily_limit) used, 0 to 1.")
	AnalysisNamesWaiting  = analysisGauge("tracked_names_waiting", "Held comments that hold a name of the set and wait to be read.")
	AnalysisNamesCommon   = analysisGauge("tracked_names_common", "Names found in more than 1% of all comments, refreshed daily: an everyday word, or a brand much talked about.")
	AnalysisNamesExtra    = analysisGauge("tracked_names_extra_per_day", "Comments a day that hold a name and that nothing else has us read, over the last 7 whole days counted, refreshed daily (NaN: no whole day counted yet).")
	AnalysisNamesUSD      = analysisGauge("tracked_names_est_usd_per_day", "What reading those comments would cost a day, at the last 7 days' cost of a comment, refreshed daily (NaN: not measured yet).")

	// Reading the loud comments (owner D-093).
	AnalysisCommentReads  = analysisCounter("comment_reads_total", "Comments stored to be read, by platform and reason (brand: names a tracked entity or a keyword tied to one; hot: on a hot-tier account's post; top: among its post's top comments by likes plus replies; sample: the fixed share of the rest).", "platform", "reason")
	AnalysisCommentCounts = analysisCounter("comment_counts_total", "Comments' counts received without their text (a partial comment record or content.metrics.v1), to rank them.")
	AnalysisRanksTrimmed  = analysisCounter("comment_ranks_trimmed_total", "Comments' counts taken out of the ranking, as they aren't among their post's best or nobody counted the post for long (analysis.comments.ranks).")

	// Held comments leaving for ClickHouse (analysis.comments.pieces).
	AnalysisHeldChecked   = analysisCounter("held_comments_checked_total", "Held comments looked up in the platform's ClickHouse, by what it has: same (this very text), newer (a later record of it), other (another text), missing.", "outcome")
	AnalysisHeldDropped   = analysisCounter("held_comments_dropped_total", "Held comments dropped here, ClickHouse having them (analysis.comments.pieces.drop).")
	AnalysisHeldPieceLate = analysisGauge("held_piece_late_seconds", "How long ago the oldest piece of held comments was over by more than analysis.comments.pieces.keep (0: none waits, or drop is off). Up to about 19 hours are normal with the keyword discovery on, whose nightly count comes first.")
	AnalysisReadBack      = analysisCounter("comments_read_back_total", "Older comments the sample takes in since its share went up, looked for in ClickHouse, by outcome (known: read before, missing: gone from there in between, read: handed to the reading).", "outcome")
	AnalysisHeldFetched   = analysisCounter("held_comments_fetched_total", "Comments among their post's top ones that weren't here any more, looked up in ClickHouse to be read, by outcome (found, missing: tried again later).", "outcome")

	// Comments that were read leaving for ClickHouse (analysis.comments.read_leaves).
	AnalysisReadChecked   = analysisCounter("read_comments_checked_total", "Comments that were read, looked up in the platform's ClickHouse, by outcome: there (it has the comment and its reading), no_comment, no_reading (it lacks one: the comment stays, and is looked up again).", "outcome")
	AnalysisOldChecked    = analysisCounter("old_comments_checked_total", "Old comments that wait for a reading, looked at by analysis.comments.old_waiting, by outcome: page, named (they stay for the page they are on, or for what they name), busy (they stay for now), there (ClickHouse has them), other, missing (it has another text, or doesn't have them: they stay).", "outcome")
	AnalysisOldSetAside   = analysisCounter("old_comments_set_aside_total", "Old comments taken off the list and held unread again, ClickHouse having them (analysis.comments.old_waiting.set_aside).")
	AnalysisReadLeft      = analysisCounter("read_comments_left_total", "Comments that were read and have left with their readings, ClickHouse having them (analysis.comments.read_leaves.drop).")
	AnalysisReadPassAge   = analysisGauge("read_comments_pass_age_seconds", "How long ago the last whole pass over the comments that were read began (0: none yet, or read_leaves is off). Up to about a day is normal.")
	AnalysisReadOpenShare = analysisGauge("read_comments_open_share", "Of the comments of the last three days looked up in the last whole pass, the share ClickHouse lacked, or their reading.")

	// Vectors for every text (analysis.vectors).
	AnalysisVectorsTexts       = analysisCounter("vectors_texts_total", "Texts looked at for their vector, by source (posts, text_in_image, description, transcript, comments) and outcome: made, there (ClickHouse has it), no_words, refused (by the model). A text met again within a while isn't counted again.", "source", "outcome")
	AnalysisVectorsRequests    = analysisCounter("vectors_requests_total", "Requests for vectors, by outcome (ok; again: it failed and is tried again; failed).", "outcome")
	AnalysisVectorsRequestSecs = analysisHist("vectors_request_seconds", "How long the outside model takes to answer a request for vectors.", prometheus.ExponentialBuckets(0.1, 2, 11))
	AnalysisVectorsTokens      = analysisCounter("vectors_tokens_total", "Tokens paid for vectors.")
	AnalysisVectorsCostUSD     = analysisCounter("vectors_cost_usd_total", "What the vectors cost, in USD.")
	AnalysisVectorsSpent       = analysisGauge("vectors_spent_today_usd", "What the vectors have cost today, of analysis.vectors.daily_usd.")
	AnalysisVectorsLate        = analysisGauge("vectors_late_seconds", "How long ago the oldest texts were written to ClickHouse that haven't been looked at for their vector (0: the job is off). Up to about 15 minutes are normal.")
	AnalysisVectorsOlderDone   = analysisGaugeVec("vectors_older_done", "1 once the texts from before the job began all have their vector, by source.", "source")

	// Outbox, erasure, rollups.
	AnalysisOutboxBacklog = analysisGauge("outbox_backlog", "Records waiting in the outbox.")
	AnalysisPublished     = analysisCounter("published_total", "Records published from the outbox, by topic.", "topic")
	AnalysisPublishFailed = analysisCounter("publish_failed_total", "Outbox records Kafka refused or didn't take, by topic; each waits and is tried again.", "topic")
	AnalysisOutboxHeld    = analysisGauge("outbox_held", "Outbox records waiting to be tried again after a failed publish.")
	AnalysisErasures      = analysisCounter("erasures_total", "Erasure requests processed by subject (author, source: fbs's fb.erasure.v1; account, person: lifecycle.erasure.v1, D-098; invalid: a lifecycle record passed over; refused: its replacement ID already stands for another subject).", "subject")
	AnalysisErasureAnswer = analysisCounter("erasure_answers_total", "Personal-data erasures answered on lifecycle.erasure_outcomes.v1, by result (done; nothing_held; refused_invalid, refused_replacement_taken: somebody has to look and send the request again).", "result")
	AnalysisErasureUnansw = analysisGauge("erasure_answers_waiting", "Personal-data erasures applied or refused whose answer hasn't gone out (apply mode): something they wait for isn't finished (rollups, face records, crops, the outbox), or Kafka hasn't taken the answer.")
	AnalysisWithdrawnMed  = analysisCounter("withdrawn_media_total", "Media records their collector withdrew (no value on content.media.v1), by outcome (noted: a new ID, kept so that the file isn't analysed later; erased: a sound's cover we held, erased in apply mode; invalid: its key isn't a media ID, passed over).", "outcome")
	AnalysisErasuresWait  = analysisGauge("erasures_pending", "Personal-data erasure requests (lifecycle.erasure.v1) kept and not applied yet: all of them in record mode; in apply mode, those waiting for analysis.erasure.hash_key.")
	AnalysisErasureRepl   = analysisCounter("erasure_replaced_total", "Records naming an erased account (D-098) when they arrived, by kind (items: stored under its replacement ID; pictures: its profile pictures and banners, not kept; profiles, candidates and locations: not stored; client_sources: a portal organisation's page, left out of its set).", "kind")
	AnalysisRollupDays    = analysisCounter("rollup_days_total", "Rollup days recomputed.")
)
