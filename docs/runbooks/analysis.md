# Analysis service operations (sb-analysis)

The design is in [docs/design/analysis-service.md](../design/analysis-service.md) and the evaluation in [docs/analysis/evaluation.md](../analysis/evaluation.md). Commands run in the analysis container or pod:
- **Compose (next to the fbs pilot):** `make analysis-cmd ARGS="..."` (`deploy/analysis/compose.yml`);
- **Kubernetes:** `kubectl -n analysis exec deploy/<release>-analysis -- sb-analysis ...` (the chart: `deploy/helm/sb-analysis`).

All times in reports and budgets are Iraq time (Asia/Baghdad, UTC+3).

## Roles and scaling

`sb-analysis run --roles` takes any of:
- **ingest:** Kafka to Postgres;
- **pipeline:** the real-time and batch lanes;
- **media:** images and videos;
- **relay:** the outbox to Kafka;
- **rollup:** daily rollups, the daily topic curation and the daily bot scoring (each job takes a database lock, so replicas never overlap).

The Helm chart (`deploy/helm/sb-analysis`) runs `analysis` (all roles but media) and `analysis-media` (media, on the ffmpeg image `sb-analysis-media`), and `sb-analysis migrate` as a pre-install and pre-upgrade hook. The hook needs only the config and Postgres (no Kafka, Valkey, S3 or AI key), and its error line says what failed: `pg: ping:` for the connection or login, `permission denied` for missing rights.

**PostgreSQL in production** is reached through DigitalOcean's PgBouncer in transaction mode, with 50 connections for every service.
- sb-analysis keeps no prepared statements: pgx describes each statement once and caches only the description (`cache_describe`, set in `internal/platform/pg`).
- It keeps no session state: only transaction-level advisory locks, with no `SET`, temporary tables or `LISTEN`.
- It opens at most 4 connections per process, and closes idle ones after 30 seconds.
- `make test-pgbouncer` (and CI) run the tests through a PgBouncer set up the same way.
- Errors like `prepared statement … does not exist` mean something bypasses `pg.Open`.
- **A full database** is waited for, with `pg: server busy; retrying` and the step (`connect` or `migrate`) in the log:
  - what counts as full: PostgreSQL's `too many connections` (53300) or `starting up` (57P03), and PgBouncer's own `query_wait_timeout`, `server login has been failing … (server_login_retry)`, `no more connections allowed`, `client_login_timeout` and `pgbouncer cannot connect to server`;
  - a pod's start waits about two minutes, then fails and the pod restarts;
  - the migrate hook waits up to 30 minutes, then fails: a failed hook blocks the deployment. Each migration is its own transaction, so a migration cut off by a full pool runs again;
  - any other error stops at once.
- **A start waits for no table that is in use, and holds nobody up** (since 29 Dec). A change of a table waits for everybody who reads it, and all who come later wait behind it. The nightly copy (`pg_dump`) reads every table for about half an hour: on 29 Dec a restart of the media reader fell into it, and reading stood still for 17 minutes.
  - what a start needs is looked up first; it changes only what is missing, which is nothing on an ordinary restart. A new month's tables are made beside the others and don't wait for readers;
  - a change that is needed gives up its place after 3 seconds and tries again every 10, for up to 45 minutes: `a table is in use; the change waits and holds nobody up` in the log, with the change's name. The migrations do the same, each file on its own. The ones marked `NO TRANSACTION` build their indexes beside the work and hold nobody up;
  - `/healthz` answers from the first moment, so a start that waits isn't ended by the liveness probe. `/readyz` says `still starting` until it is through.
- **It touches the database as little as it can while idle** (the master, 7 Nov: idle polls kept the shared database's connections busy):
  - an empty queue is polled by one worker for all of them, and less often each time it is still empty: the real-time lane from `realtime.poll` (1 s) up to `realtime.idle_poll` (15 s), the media queue from `media.poll` (2 s) up to `media.idle_poll` (30 s), and the outbox from 0.5 s up to 10 s. Work found sets the wait back and wakes every worker;
  - a real-time item is claimed within `idle_poll` after its 20 s `wait`, so still within about a minute;
  - `/readyz` pings PostgreSQL at most once a minute and answers from that ping in between, a failure included; `/healthz` (liveness) doesn't touch the database;
  - the queue and outbox gauges are refreshed once a minute while idle.
  An idle `analysis` pod sends about 20 queries a minute (before: about 12 a second); an idle `analysis-media` pod under 10 (before: about 2 a second).

Credentials come from the platform's secrets (`platform-credentials`, `ai-provider`); the chart creates no topics and registers no schemas. Scaling:
- **Ingest:** scales on Kafka lag (KEDA).
- **Pipeline:** I/O-bound; one replica handles ~10 items/s with batching. More replicas share the queue safely (`SKIP LOCKED`).
- **Media:** scale on `sb_analysis_media_ttl_at_risk_new` and the pending `media_jobs`.

## Lanes: real time or batch

- **Real-time lane (results within minutes):**
  - items that mention an entity a client tracks (`analysis.urgent.tracked_entities`, `sb-analysis entities track`);
  - items from hot-tier accounts: their posts, and the comments on them.
- **Batch lane:** everything else, at half price (within 24 hours).
- **The hot tier, until the platform's account registry publishes tiers:**
  - `analysis.urgent.hot_accounts` (source ids such as `fb:page:123`);
  - the accounts clients monitor (`sb-analysis sources monitor --client c --source fb:page:1`), re-read every `analysis.urgent.refresh` (1 minute). Turn that off with `analysis.urgent.watchlists: false`.

  A failed read keeps the last list. Media (images, videos) stays real time: its files are deleted at their deadline.
- **To look:** `sb_analysis_queue_depth{lane="realtime"}` against `{lane="batch"}`. Each real-time item costs about twice a batch one, so every hot account adds to the daily spend, which the budget caps.
- **How a batch round works** (at start, then every `batch.submit_every`, 10 minutes; before 11 Nov the first round waited 10 minutes):
  - it claims up to `batch.max_items` (10,000) due items per route, leased for `batch.submit_lease` (15 minutes) only;
  - it builds the requests and sends each batch as soon as `batch.max_requests` (1,000) of them are built. Building runs at about 10 requests a second (a few database round trips each), so a round of 10,000 items takes about 10–15 minutes. Before 11 Nov nothing was sent until the whole round was built, and a restart in between lost the round's work. Each request repeats the prompt and output schema (about 23 KB), so a batch body is about 25–35 MB in memory;
  - a request counts against the budget at its estimate as soon as it is built, before it is sent;
  - once a batch is recorded, its items are leased for `batch.lease` (26 h, longer than the provider's 24 h);
  - on an error before a batch is sent, the round closes the requests built for it and releases the items not yet built. Batches already sent are followed as usual.
- **Sending and collecting run apart** (since 11 Nov): the batch lane sends a round every `batch.submit_every` (10 min) and collects finished batches every `batch.poll_every` (1 min), in two loops of their own.
  - **Why:** collecting a batch of 1,000 results took about 6 minutes in production, and a poll checks up to 10 batches. With both in one loop, no batch was sent from 21:18 to past 22:30 Iraq time on 11 Nov, with nothing in the log.
  - **A poll** checks up to 10 open batches, one at a time (30 min lease, enough to collect it), and collects those finished. It takes the batches never checked first, then those checked longest ago, and when it ends it puts the ones still running back behind the others, so every open batch has its turn however many there are.
  - **Why the order** (since 12 Nov): a poll took the 10 oldest each time and gave back the running ones as they were, so the next poll took the same 10. On 11–12 Nov, with the 10 oldest still running at the provider, about 20 newer batches that had ended (18,000 answers) waited uncollected for hours, with nothing in the log: no check failed.
  - **A batch whose collection fails** is held back for 10 minutes, and the poll goes on to the others; the error names the batch (`analysis: batch poll … batch msgbatch_… (comment): …`). Before 12 Nov it was given back at once and, being the oldest, claimed again by the same poll's next check.
  - **A collection** stops after 25 minutes (a stuck download) and is retried.
  - **Each result** is stored within 2 minutes, or left for the batch's next try (`analysis: batch result not stored; left for the batch's next try`, the first three of a batch) while the batch's other results are stored; the batch ends once every result is stored. The writes stop waiting for a lock after 30 seconds (`lock_timeout`, SQLSTATE 55P03). Since 12 Nov: one collection waited half an hour before storing its first result, holding back its other results and every batch after it.
  - **Speed** (since 12 Nov): a batch's results are stored by `batch.collect_workers` (2) at once, each in its own transaction and connection (keep it below `postgres.max_conns`, 4 in production). Each result's writes go to the database in one round trip; only the reads that decide them (the item's row and state, a duplicate check, the author's bot flag) go alone. On 12 Nov, one statement a round trip, about 100 a result of 8 items, made 1,000 results take 22 minutes (1.3 s each); now about 25 round trips a result, two results at a time.
  - **Sending waits for collection:** no round is sent while more than `batch.max_open` (30) batches are open, with `analysis: batch round skipped: too many batches open, collection behind` (about 15–25 are open when collection keeps up). Nothing is paid for meanwhile; the items wait in the queue.
  - **Progress:** `analysis: batch collecting` when a batch's results are downloaded (with their number and the download's seconds), then every 250 results; `analysis: batch collected` at the end. A collection's error names its step (status, results download, a result, requests without a result).
  - **To watch:** `sb_analysis_batch_last_poll_timestamp_seconds` (the collector is alive) and `sb_analysis_batch_last_collect_timestamp_seconds` (a batch was last collected then). An alert on the second staying more than an hour old while `sb_analysis_open_batches` is above 0 catches a stuck collector; `sb-analysis batches --since 4h` shows which batches have ended at the provider.
  - **To see it:** every round logs `analysis: batch round` (route, items claimed, items after the top-up, requests sent, batches, seconds), or `analysis: batch round: nothing to claim`. Each collection logs `analysis: batch collected` with its route and seconds. A round held back by the provider's circuit logs `analysis: batch provider unavailable (circuit open)`, and every circuit change logs `analysis: provider circuit changed`.
  - **Collection keeps up:** at about 170 requests a minute it collects about 50,000 comments an hour at 4–5 a request, against about 25,000 an hour that the $30 comment cap allows on average. If `sb_analysis_open_batches` keeps growing, collection is falling behind. Items of a batch not collected within `batch.lease` (26 h) would be sent again.
- **Requests that fail in a batch** (since 27 Dec): the log names the reason once per batch and reason, the three most frequent, with how many failed: `analysis: batch requests failed` (text and picture batches). Before, the reason stood only in the database.
  - **A whole text batch without an answer** (at least 10 requests, all failed for the same reason) is the fault of what every request shares, such as the answer's schema, the account or the provider, and not of the texts. So no text loses one of its `limits.max_attempts` tries, and the route sends no further batch for 15 minutes. An answered batch ends the pause, and so does a restart, so a changed setting is tried at once.
  - **To see it:** `analysis: a whole batch came back without an answer` in the log, `sb_analysis_batch_unanswered{route}` at 1, and the alarm `AnalysisBatchesUnanswered`. It goes back to 0 with the first answer.
  - **"Schema is too complex for compilation":** the topic list is too long for the answer's schema. Set `analysis.topics.schema_ids` to `topics`, and to `none` if that fails too ([a shorter request](#a-shorter-request)).
- **Work a stopped round left behind** (a crash or restart between claim and send) comes back at the start of the next round, with `analysis: released batch work that was claimed but never sent` in the log:
  - requests recorded but never given a batch, older than `batch.submit_lease`, are marked failed, so their estimates stop counting against the day's budget;
  - items leased long but not in a sent batch are released.
  - Before 11 Nov a round leased its items for 26 h before sending, and claimed up to 100,000 items into batches of 5,000 requests (over 100 MB each). A crash then held them for 26 h, with their estimates counted against the budget.
- **A round shares its claim across platforms** (since 12 Nov): each platform waiting gets an equal share of `batch.max_items` of its oldest **live** items (priority normal or urgent), then whatever is left goes oldest first across all of them, live before backfill.
  - **Why:** a round took only the oldest items of all platforms. Instagram's items, arriving from 11 Nov, waited behind about a million older ones of TikTok, YouTube and Facebook: none analysed in a day.
  - **What it changes:** only the order within a round; the budget and the round's size are as before. A platform with less than its share leaves the rest to the others. Backfill items never take a live platform's share.
  - **The lookup:** `analysis_queue_platform_idx` (migration 00012) on (lane, route, the content ID's platform code, priority, enqueued_at), built concurrently. The queue has no platform column, so nothing needed a backfill.
  - **The money is shared too** (since 25 Dec): a round's requests go out in turns, the next one always from the platform that has had the least of the route's money today. So wherever the day's cap ends the round, every platform with comments waiting has had the same, and one that starts later in the day catches up. A platform with nothing left to send leaves its part to the others.
    - **Why:** requests went out in the order their items were claimed. When the money ended inside a round, it had all gone to the platform waiting longest (measured: 147 comments to 0), and the top-up below went to that platform first as well (150 to 50).
    - **What it doesn't change:** the caps, and the priority: the comment sample and history of one platform never go before live comments of another. The real-time lane, pictures and videos aren't shared this way.
    - **To see it:** `sb-analysis stats` prints `by platform: …` under the comment and post routes' spend today. No setting.
  - **To see it:** `sb-analysis stats` gives each platform's waiting items: how many are in a request sent and not answered yet, how many wait behind the live ones (the comment sample and history), how many of those are [history](#history), how many published within `batch.recent_first` are not sent yet, and how long the oldest not yet sent has waited (`… 72600 waiting (40000 in flight, 9000 behind the live ones, of them 6000 history, 1200 published in the last 48 h not sent yet; the oldest not sent for 9.8 h) …`). Results of items in flight come when their batch ends (`sb-analysis batches` shows the provider's progress).
- **Recent items first** (CLIENT-REQ-018, the owner confirmed it on 13 Nov; `batch.recent_first`: 48 h, 0 = off): within each platform's share, live items published within the window are claimed before its older ones; what is left of the round takes the recent live items of all platforms before the oldest of all.
  - **The order:** priority first, as before (the comment sample and history never come before a live item, however recent). Among recent items, the oldest queued go first. An item stops counting as recent once it is older than the window.
  - **The backlog still drains:** older items, oldest first, fill every round whenever fewer recent items wait than it claims.
  - **The lookup:** an item can't be queued before it was published, so the recent ones are read from `analysis_queue_platform_idx` by queue time since the window's start: only the entries queued in the last 48 h, not the backlog. No new index.
  - **To see it:** the stats line's `published in the last 48 h not sent yet` (shown while it is on) should stay small next to the waiting total while the backlog drains.
- **New short posts before comments** (`batch.posts_first`, off by default; since 29 Dec): a post of up to `grouping.post_short_chars` (280) characters is read on the comment route, from the comments' amount. Off, it waits in one line with the live comments, so it waits as long as they do. On, a round takes the new short posts first, the platforms in turns, then fills up with comments, and sends its requests in that order: the money goes to the posts first.
  - **What it changes:** the order only, not the day's amount. The comments get what the posts leave. Old posts ([history](#history)) keep their place.
  - **The price:** a page's posts then go out in the first round after they come, often one to a request, so they cost what a comment sent alone costs, not what one in a full request does.
  - **To see it:** `analysis.analysis_queue_live_posts_idx` (migration 00082) holds the new posts waiting; the route's oldest item (`sb_analysis_queue_oldest_seconds`) can still be a comment.
- **Short posts on the posts' route** (`grouping.post_short_chars: 0`; the default stays 280; since 29 Dec): every post then goes to the posts' route and is paid from its amount, where new posts come before old ones and no comment stands before them. A platform's posts share a request there whatever their page, so a short post costs much less than on the comments' route, where a page's few posts often go alone. Raise the posts' amount (`routes.post.daily_usd`) by what the short ones need when setting it.
  - **Those waiting already move too:** at start and then every hour, posts longer than `post_short_chars` that wait on the comments' route go to the posts' route and keep their place in the line, old ones as well. The log says `analysis: posts brought to the posts' route`. Setting 280 again sends only later posts back to the comments' route.
- **Comments wait for company** (`batch.comments_wait`, `0s` = off by default, at most 12h; since 29 Dec): a round goes out every 10 minutes and takes what is there, so with enough money most requests carry only a few comments of a post, and each request has a fixed price of its own (about $0.000185, against $0.000042 a comment). With `6h`, a new comment waits up to 6 hours; the first of a post whose wait is over takes the others along, those that came later too.
  - **Who doesn't wait:** comments of the hot list, comments that name a brand, old comments, posts, and edited ones. A post's comments also go as soon as 40 of them wait (`grouping.max_items`): the request is full then.
  - **What it costs in time:** a comment's reading comes up to that much later. A client's page is spared only if it is on the hot list.
  - **Switching off:** comments that wait already keep their time, so the last ones go within the old waiting time.
  - **It isn't a backlog:** the route's oldest item (`sb_analysis_queue_oldest_seconds`) and the number waiting go up by design. The alarm starts at 30 hours.
- **A new YouTube video waits for its description** (`batch.title_wait`, `0s` = off by default, at most 6h; since 2 January 2027): YouTube's collector sends a video with its title first and with its description about 12 minutes later. 2,860 videos a day were read in between and then again, for about $0.40 a day (the platform's count). With `20m`, a new post that came with its title alone waits so long and is read at once when the description comes. One that has none is read 20 minutes later than before; the collector can't tell us which these are.
  - **Who doesn't wait:** posts of hot and clients' accounts, those that name a client's brand, old posts, and edited ones.
  - **To see it work:** YouTube's second readings of posts go down; the number waiting goes up by some hundreds. With `media_context.wait` on, this is part of [that wait](#posts-wait-for-their-pictures-and-videos).
- **Each post names its own page** (since 29 Dec): a request of the posts' route holds posts of several pages. Until then it named only the first post's page, so the others were read as if that page had published them. Now each post carries its page and what the registry finds in the page's name; with posts of one page alone, the page stands once above them. The accuracy check (`sb-eval`) had the same fault and is corrected too. The instructions are the same, so the prompt's version stays `p5`.
- **A post waits on one route** (since 29 Dec): the length of its text picks the route. A YouTube video comes first with its title alone (short) and then with its description (long). It then stood on both routes and was read, and paid for, twice. An edited post now leaves its other route. The hourly step above also takes out the double entries from before, and those of posts read with this text already.
- **A round fills its threads** (since 11 Nov; the platform agreed): after claiming the oldest `batch.max_items` items, a round also claims each claimed thread's other waiting comments, up to `grouping.max_items` (40) a thread and `batch.top_up_items` (10,000) in all. The platforms' threads take turns (since 25 Dec).
  - **Why:** a claim of the oldest items held one or two comments of most threads, so most requests carried one or two comments. The cached prompt and schema (most of a comment's cost) were read once for each.
  - **What it changes:** only how full requests are. The prompt, the grouping by thread and its limits are as before. Comments retried after a fault of their own answer aren't taken; they still go alone.
- **A round fills its pages too** (since 11 Nov; the master agreed): short posts (up to `grouping.post_short_chars`, 280) go on the comment route, grouped by page. After the threads, a round also claims each claimed page's other waiting short posts, up to `grouping.max_items` a page, within the same `batch.top_up_items`. Long posts (the post route) pack together whatever their page, so they aren't topped up.
  - **How it finds them:** a short post's queue entry carries its page (`analysis_queue.source_id`, migration 00011, with `analysis_queue_source_idx` built concurrently).
  - **The backfill:** entries queued before 00011 get their page from a backfill in the `rollup` role. It reads 10,000 comment-route entries a pass in content-ID order, with a 2-second pause between passes, and keeps its place in `analysis.backfills`, so a restart goes on where it stopped. Once done it does nothing more. Until then, the posts it hasn't reached are claimed as before, without a top-up.
  - **To see it:** `sb-analysis stats` prints `page backfill (…): running: N queue entries read, M given their page`, then `done: …`. The log says `analysis: page backfill done`.
- **A full group's answer fits:** the comment and post routes' `max_tokens` are 16,000 (since 11 Nov; before, 6,000 and 2,000). A cut-off answer fails every item in it, and they then go alone. Only the tokens written are paid, but a cut-off answer is paid in full for nothing.
  - **A request carries no more items than its answer fits** (since 11 Nov): at most 60% of the route's `max_tokens` at the route's measured output tokens per item (the measure the estimate uses), within `grouping.max_items` and `max_chars`.
  - **Why:** long posts went 13–14 a request (`max_chars` 12,000 was the only limit) and need over 1,100 output tokens each, so 9,344 were cut off at 16,000 on 11 Nov. Comments, at about 90 output tokens each, are held by `max_items` (40) as before; long posts now go about 8 a request.
- **Who goes alone** (since 11 Nov): an item is sent in a request of its own only when it was tried before and its last failure was about its own answer: invalid or truncated output, missing from the answer, or refused. An item back for another reason (never sent, aborted by a shutdown, errored or expired in its batch, no result) groups with its thread as usual.
  - Until then every item tried before went alone. The oldest backlog, almost all tried before (the old 26 h leases, restarts, errored batches), went out one item a request: 61,530 requests for 61,530 items in 6 h on 11 Nov.
  - **To watch:** `sb_analysis_items_topped_up_total{route}`, the `analysis: batch round topped up its threads and pages` log line (comments and posts added, and how many threads and pages), and in `sb-analysis stats` the items per request and the cost per 1,000 items. Also `sb_analysis_output_repairs_total` (`duplicate_item`, `unexpected_item`), in case fuller requests answer less cleanly.
  - **To turn it off:** set `batch.top_up_items: 0` and restart. The thread index it uses (`analysis_queue_thread_idx`, migration 00008) is built concurrently, without locking the queue.
- **Per platform:** `sb-analysis stats [--since 24h]`, run in the analysis pod, prints for each platform:
  - items ingested, analysed (refused among them), waiting in the queue now, and in the dead letters;
  - media files announced, analysed, and their states now (pending, done, skipped, failed, gone), with how many were acknowledged to their collector (done, skipped and failed are; gone ones aren't owed an ack) and why files were skipped (`policy:image/thumbnail` and so on);
  - the files pending now by time to their deadline (past it, within 12 h, 12-24 h, 24-48 h, later or none), and how many of them wait for their post (since 11 Nov);
  - files waiting to be tried again after a failure (now), and why files are retrying or failed (failed in the window), by kind, largest first. A reason is the error's first 100 characters with digits shown as `#`, so the same failure on different addresses counts together. Errors name a file at most, never its content (since 11 Nov);
  - the outbox waiting to be published, by topic;
  - the provider requests sent in the window, by route and lane (since 11 Nov):
    - how many were done, failed and still in flight;
    - the items they carried, items per request, and how many carried one item;
    - per done request: input, cache-read, cache-write and output tokens, and the real cost per 1,000 items;
    - why requests failed, by reason (the error's first 100 characters, digits as `#`). A failed request got no answer (never sent, aborted by a shutdown, errored or expired in its batch), so nothing was paid for it;
    - per route, the items sent in more than one request (a retry after a failure, an errored or expired batch request) and the extra sends;
    - the cache-read tokens per request are the cached prompt and schema itself;
  - the queue now, per route, by tries counted (none, one, two, three or more), how many last failed on their own answer (they go alone), and why entries came back (top 8 reasons). It scans the queue;
  - what the real-time lane's rules have to work with: hot accounts in the config, the accounts clients monitor (when `urgent.watchlists` is on) and by how many clients, and the entities clients track. With none, every item takes the batch lane.

  It is read-only and prints counts only. `sb_analysis_items_ingested_total{platform}` counts each item under its own platform; before 11 Nov a batch mixing collectors counted under its first item's platform.
- **To see the open batches:** `sb-analysis batches [--since 24h]`, run in the analysis pod. It prints each open or recent batch with its requests here (submitted, done, failed) and the provider's status and counts (processing, succeeded, errored, canceled, expired), with when it was sent and when it expires. It is read-only and prints no content.
- **A provider without a batch API, or the fallback after `batch.fallback_after`,** analyses a round's items in real time under the same claim. With more than one replica, a round that takes longer than `batch.submit_lease` can be claimed again by another.

## Queue backlog

**Look:**
- `sb_analysis_queue_depth` and `sb_analysis_queue_oldest_seconds` by lane and route;
- `make analysis-status` on the pilot.

**Causes, in order:**
1. **The budget paused work** (`sb_analysis_budget_paused == 1`): see [Budget](#budget).
2. **Provider errors** (`sb_analysis_provider_requests_total{outcome="error"}`): see [Provider outage](#provider-outage).
3. **Batches not collected** (`sb_analysis_open_batches` grows): check that a pipeline replica runs and can reach the provider. Batches finish within 24h; results stay downloadable for 29 days, so a restart collects them.
4. **Real-time lane slow** at a burst: raise `analysis.realtime.workers`, or set `analysis.urgent.tracked_entities: false` to send fewer items there.

### History

**Old items wait behind everything else** (the master, 23 Dec). A first read of an account brings weeks of its posts, and only YouTube's collector marks them as a backfill, so they used up each day's budget within hours and the day's new posts waited for the next day.
- **What counts as history:** a post or comment published more than `analysis.history.after` (72h) before its collector saw it, whatever the mark, the account's tier or the names in it; anything marked `CRAWL_MODE_BACKFILL`; and the pictures and videos of such a post or comment (counted to when the file was announced). An unknown time isn't history. An account's own picture never is.
- **The order:** history has the last priority (3), behind urgent (0), live (1) and the comment sample (2), always in the batch lane.
- **The order among old items** (`analysis.history.newest_first`, off by default, since 26 Dec): off, the longest waiting go first, whatever they are. On:
  1. every old post;
  2. then the old comments of the 1-in-10 sample, also those that are read for another reason too: the sample is the fair base for percentages;
  3. then the other old comments (a post's top ones, those of hot accounts, those naming a brand).
  - **The last 30 days come first** (`analysis.history.first_within`, 720h): all three steps for what was published in them, then all three for what is older. `0`: no such first part.
- **A line of its own for old text** (`analysis.history.line`, off by default; needs `history.newest_first`): money for old posts and comments beside the day's budget. `daily_usd` is the most it pays a day, `total_usd` the most in all; both must be above 0.
  - **For posts alone:** set `history.first_within: 0s` with it. Otherwise the most liked comments of the last 30 days go before older posts and take the money.
  - **While it has money,** old text is paid from it alone, in the order above, and the day's budget is left to everything else. The line counts against no cap, so a day may cost `budget.daily_usd` and `history.line.daily_usd` together. Once the day's amount is spent, old text waits for the next day.
  - **It stops by itself** when the total is spent (less than 5 cents left). Old text then goes on within `history.budget_share`, as without the line. A higher `total_usd` goes on where it stopped: it is the total since the line was first used, not of a new round.
  - **The total is counted from the requests** the line paid (`provider_requests.old_line`, migration 00068), so a restart, a new day or switching it off and on loses nothing.
  - With `budget.spread` its day opens hour by hour like the caps. It uses batch prices only: while the batch API is down it waits, and never goes to the fallback model.
  - Text only: old posts' pictures and videos stay within the media routes' caps, and embeddings within theirs.
  - **To look:** `sb-analysis stats` ("line for old text": today, in all, left), `sb_analysis_old_line_today_usd` and `sb_analysis_old_line_left_usd`. "Spend today" and `sb_analysis_spent_today_usd` don't include it.
  - In each step the newest published go first, and the platforms take turns, one item each. Old items stay behind everything else and within `budget_share`.
  - A request is still filled up with its thread's other comments, or its page's other short posts, but not with old ones whose step hasn't come.
  - **What waited before this** (migration 00067) gets its place in line once the switch is on, 10,000 entries every 2 seconds: about 10 minutes for 2 million. Until then those entries come last. `sb-analysis stats` shows how far it is.
  - **To see it:** `sb-analysis stats` lists, by platform, the old posts, sample comments and other comments not sent yet, and how many of them are of the last 30 days.
  - **To go back:** set it to `false` and restart. Nothing is lost either way.
- **The budget:** history is sent only while its route's spend today is under `analysis.history.budget_share` (0.5; for pictures and videos `analysis.media.history_share`, 0.5) of the route's `daily_usd`, or of the day's cap for a route without its own. It also waits whenever the comment sample does (`sample_budget_share`). The route's whole spend counts, live items too, so half of each cap is always left for live items.
- **Nothing is dropped here:** posts and comments wait in the queue. **Pictures and videos can be lost:** they look again every hour, but their collector deletes them at their deadline (72 hours). Old files come after new ones (see [Media](#media)). Watch `sb_analysis_media_ttl_at_risk`; `sb_analysis_media_total{outcome="history_waits"}` counts each time one was put back.
- **To see it:** `sb-analysis stats` gives each platform's history among the waiting. `sb_analysis_queue_oldest_seconds` leaves history out.
- **To change it:** set either value and restart. `after: 0` leaves only the marked backfills; `budget_share: 1` removes the reserve but keeps the order. Pictures and videos have a share of their own since 2 January 2027: `analysis.media.history_share`. An item keeps the priority it got when it came in.
- **Migration 00053** gave the priority to what was already waiting, with 3 days whatever the setting.

**The comment sample** (the owner's D-053, 11 Nov): `analysis.comments.sample_share` (production 0.10) is the share of comments analysed.
- **Which ones:** a comment is in or out by its content ID alone (a hash), so the same comment always gets the same answer, on every platform, the backlog included. Posts aren't sampled.
- **Outside the share:** a new comment is counted, not analysed. Its raw text stays with the platform (ClickHouse; fbs's Postgres for Facebook) for a later analysis. `sb_analysis_items_ingested_total{outcome="not_sampled"}` counts these. Since 20 Dec (D-093) it is also held here, unread, in case its likes and replies place it among its post's top comments: see [Reading the loud comments](#reading-the-loud-comments).
- **Always kept:**
  - a comment naming a tracked brand, from a hot account, or among its post's top comments ([Reading the loud comments](#reading-the-loud-comments));
  - a comment that takes the real-time lane (hot account, tracked entity);
  - a comment already stored, so its edits and deletions keep it current.
- **To read it:** `sb-analysis stats` prints per platform the comments received, those in the sample, those kept outside it, and the factor to scale analysed comments by (1/share). Counts are per Iraq day (`analysis.comment_sample_daily`). A re-sent comment counts each time, in or out alike, so sampled ÷ received stays close to the share.
- **To change it:** set the value and restart. A larger share takes every comment a smaller one took, plus more. Comments outside the old share that were never stored come back only by a backfill from the platform.

**The queue's cap (backpressure):** at `analysis.backpressure.max_queue` items (200,000; production 3M, resuming at 2.9M), counted over the whole queue (every route and lane: `sum(sb_analysis_queue_depth)`), ingest stops taking new comments: `sb_analysis_ingest_paused` is 1, and they wait in Kafka.
- **Posts keep flowing** (since 11 Nov) until the much higher post cap, `max_queue_posts` (1,000,000; they resume at `resume_queue_posts`, 900,000). A post's media files wait for it (`analysis.media.owner_wait`), its captions included. Before, the pause held posts too, and tks's covers and videos waited behind them.
  - Letting posts through brought in the posts' Kafka backlog at once: about 420k items in the first hour on 11 Nov. Short posts (up to `grouping.post_short_chars`, 280) queue on the comment route, so the post route's depth undercounts them. There they are paid from the comments' amount and wait in the same order as the comments always read: when that route is behind, so are they, while `sb_analysis_queue_oldest_seconds` of the post route stays low.
  - At the post cap `sb_analysis_ingest_posts_paused` is 1, `AnalysisIngestPostsPaused` warns after 30 minutes, and the log says `new posts wait in Kafka too`. That is a safety valve against one collector's backfill.
- Media announcements and erasures keep flowing too.
- Ingest of comments resumes once the queue is down to `resume_queue` (150,000). The queue can pass the cap by one ingest batch, plus the posts.
- **Kafka keeps 7 days.** Comments paused longer than that are gone from Kafka, and comes back only through a backfill from the permanent store. `AnalysisIngestPaused` warns after an hour paused.
- **To clear it,** fix the cause above. Raise `max_queue` only if Postgres has room: each queued item is a row.
- **The count** reads the whole queue, for the readers, the ranking and the old top comments together at most once every `check_every` (15 s). Tried here with a million rows: 0.06 s of one processor, 0.11 s for the gauges once a minute.
- **Never stopping the intake** (`analysis.backpressure.hold_comments`, off by default; since 25 Dec): no comment waits in Kafka, so none is lost after its 7 days. Needs `always_top` above 0.
  - **At `max_queue`:** history of the 1-in-10 sample is held unread in `analysis.comment_holds` instead of queued. New comments of the sample still queue.
  - **At `max_queue_posts`:** all of the sample is held, and the ranking job waits (its work list keeps every post). Posts wait in Kafka there, as before.
  - **Always queued, whatever the depth:** comments naming a client's brand, from a hot account, or urgent. A held comment that reaches its post's top 50 is queued too (at the post cap: once there is room; an old one: see `hold_old_top` below).
  - **Posts by their own number** (`max_waiting_posts`, `resume_waiting_posts`; 0 = off; since 29 Dec): posts then wait in Kafka only while that many **posts** wait here, however many comments do. A list full of comments no longer stops the posts of a client's page. `max_queue_posts` stays, and from there on holds back comments only: all of the sample, and the ranking. `sb_analysis_posts_waiting` shows the number; `sb_analysis_ingest_posts_paused` is 1 at the limit. A post that waits on two routes counts twice.
  - **Old posts' top comments** (`hold_old_top`, off by default; since 29 Dec): from `max_queue` on, a comment older than `history.after` that only its place among its post's top 50 would have read stays held. Its post goes on a list (`analysis.comment_rank_later`) and is ranked again once the queue is down to `resume_queue`, 2,000 posts every `comments.rank_every`. So the first load of a platform's old posts can't fill the queue. New posts' top comments are queued as ever. `sb-analysis stats` prints how many posts wait, `sb_analysis_comment_tops_waiting_total{platform}` counts the comments each time their post is ranked. What is queued already stays queued. Switched off, the posts come back by themselves, even with a full queue.
    - **How long they can wait:** as long as the comment is here, without end. With `comments.pieces.drop` on it is fetched from ClickHouse, which looks back 90 days; with `comments.ranks.keep` on, a post nobody counted for `ranks.days` (35) leaves the ranking. After that they aren't read by themselves any more; ClickHouse keeps them.
  - **Values for production:** `max_waiting_posts: 1000000`, `resume_waiting_posts: 900000`, `hold_old_top: true`; `max_queue` 3M / 2.9M and `max_queue_posts` 8M / 7.9M stay. On 27 Dec 164,000 old posts waited, so posts are far from their limit.
  - **What was left out is counted:** `sb-analysis stats` prints it per platform (`left out so far because the queue was full`), each comment once. `sb_analysis_comments_left_out_total{platform}` counts one sent again twice. `sb_analysis_comments_holding` is 1 while it happens; `sb_analysis_ingest_paused` stays 0.
  - **Nothing is deleted.** A comment left out is marked (`comment_holds.left_out`) and stops counting once it is read: by reaching the top, or when it is sent again with room in the queue. Nothing reads the others by itself yet.
  - **The sample's scale:** while comments are left out, `read by the sample` is less than the share. Scale only days without any.

## Comments that arrive faster than they are stored

From 30 December, midday, to 1 January more comments came in than the service could store, and for about 40 hours it was hours behind. One reader took every topic in turn, so pictures, videos and posts waited behind the comments, and a file lives only 72 hours. Two settings change that; both are off by default:

```yaml
analysis:
  ingest:
    comments_apart: true   # comments and their counts have a reader of their own
    comment_workers: 4     # how many store comments at once
  postgres:
    max_conns: 8           # at least comment_workers and 4 more, or the service doesn't start
```

- **`comments_apart`:** posts, media announcements, erasures and account profiles no longer wait behind comments. Both readers are in the same consumer group (`sb-analysis`), so turning it on or off goes on where the last reader stopped, and nothing is read again.
- **At a start** the comments' reader joins the group only once the other one is in (or after a minute), because a group takes nobody in while one of its readers stores a batch. If a reader drops out later, it gets back in when the other one's batch is stored, after 5 minutes at the latest.
- **`comment_workers`:** a batch is split by the records' key, the post. A post's comments and counts stay with one worker and in their order. A share that can't be stored is tried again by itself, every 2 seconds; the offsets are committed once every share is stored.
- **Workers don't block each other:** rows that several posts share (the day's counters, accounts, the places people's names state) are written in one fixed order, and a page's picture that somebody else holds is left to the page's next comment. `sb_analysis_ingest_retries_total` stays at 0; PostgreSQL's log would name a `deadlock detected` (`40P01`).
- **Measured** on a small test machine with 40,000 comments and as many counts: 1,500 records a second with one reader, 5,100 with four workers. With a slow disk made up it was 2.4 times as much. A file announced in the middle waited about a second instead of the whole wave. Memory rose from 214 to 350 MiB at the most.
- **What it can't do:** if the database itself waits for the disk, more workers help less. Look at what its connections wait for before raising the number.
- **Turning a worker count up:** try 4, look at the three metrics for an hour with many comments, then decide. Turn both settings off to go back.

| Metric | What it says |
|---|---|
| `sb_analysis_ingest_delay_seconds{part}` | how old the oldest record of the batch being stored is; 0 when nothing waits |
| `rate(sb_analysis_ingest_store_seconds_total{part}[5m])` | the share of the time a reader was storing; close to 1 means it can't take more |
| `rate(sb_analysis_ingest_records_total{part}[5m])` | records stored a second |
| `increase(sb_analysis_ingest_retries_total{part}[1h])` | shares that couldn't be stored at once; 0 unless the database is down or refuses something (the log says what) |

`part` is `all` with one reader, otherwise `first` (posts, media, erasures, profiles) and `comments`.

## Reading the loud comments

Since 20 Dec 2026 (the owner's D-093, item 6; REQ-026), the comments people react to and those naming a client's brand are always read, and the 1-in-10 sample covers the rest. Each new comment stored gets the reason it was read, in `content_items.read_reason` (also in `agent.items`):

| Reason | Which comments | Config |
|---|---|---|
| `brand` | Names a tracked entity (an own brand, a competitor or the watch list: the entity finder, unambiguous aliases only), or a keyword of the owner's list tied to one. A keyword is tied when its group is a tracked entity's ID, or its spelling finds one tracked entity; its current non-ambiguous variants count with it. The tie is worked out again every minute (the log gives the count of tied keywords, never the keywords). | `analysis.comments.always_brand` (true) |
| `hot` | From an account in `analysis.urgent.hot_accounts`, as before. | |
| `top` | Among its post's `always_top` (50) comments by score, with a score of at least `top_min_score` (1): its likes (else the total of its reactions) plus its replies. Replies count as comments of their post. A comment with no reactions falls to the sample. | `always_top`, `top_min_score`, `rank_every` (2 min) |
| `sample` | In the hash sample (`sample_share`, production 0.10), as before. | `sample_share` |
| `post` | A post (posts are not sampled). | |

A comment stored before (or by an older version) keeps its stored reason, or none. The reason goes out with each result on `analysis.result.v1` as `read_reason` (contracts v1.6.0; empty for items stored before 20 Dec).

- **Counts:** the counts come with each comment record (a record with counts and no text, a partial one, counts too) and, with `analysis.comments.metrics_topic: true`, from `content.metrics.v1` (the platform's count updates, keyed by post; `target_kind` comment, `parent_id` its post). Post metrics are not used. Each comment's latest counts are kept in `analysis.comment_ranks` (the latest observation wins), so a post ranks all its comments, read or not. Or only its best: [A shorter ranking](#a-shorter-ranking).
- **Held comments:** a new comment outside every group above is held unread in `analysis.comment_holds` with its text (the latest version wins; a deletion marks it `deleted`, never removes it). Nothing is deleted outside erasure. Only with `always_top` above 0.
- **Their disk** (`analysis.comments.short_holds`, off by default; since 27 Dec): a held comment takes about 1,540 bytes with its indexes, as its record is kept whole, with empty fields and those the row has as columns. On, a new one is kept short, in about 790 bytes, and one sent again with nothing new but the time it was seen and its score isn't written again.
  - Nothing stored is rewritten by the switch. A comment kept whole takes the short form only when it is sent again, as it is written then anyway. The file doesn't shrink.
  - **Turning it on:** in a change of its own, once every pod runs a version that has the setting. An older version can't read short records.
  - **Turning it off** is safe at any time: whole and short records are both read. But go back no further than the version that brought the setting.
- **In pieces** (`analysis.comments.pieces.enabled`, off by default; since 27 Dec): `comment_holds` stays one table to read, and underneath each 3 hours are a table of their own (`comment_holds_p<year month day hour>`, UTC), so that a piece can later be dropped whole. The setting itself drops nothing. The list from before becomes the first piece, `comment_holds_first`. It serves the [design](../design/comments-kept.md) for a database that keeps only what is waiting.
  - **Turning it on:** once every pod runs a version from 1 January 2027 or later (before, its lock didn't hold behind PgBouncer), and `short_holds` is on. The rollup role first reads the whole table, which holds nobody up, then swaps the names. For that it waits at most 3 seconds for the writers; otherwise it tries again 10 minutes later and logs `loop failed` with `loop=comment-pieces`.
  - **It can't be undone by turning it off,** and a version from before the setting can't set a comment aside any more: its intake would stop. So go back no further than this version. In an emergency the way back of migration 00074 makes one table of it again. It copies every row, and the intake must stand still for that.
  - A new index on this table can't be made with `CONCURRENTLY` on the whole then, only on each piece.
- **What is kept about comments:** `sb-analysis comments stored [--sample 0.5]`, or the Job (`archiveReport.report: comments-stored`, `args: []`). Over so many in 100 of the tables' pages it counts, by platform, the comments set aside, how many have a like, how many came again, and how long after their text those read later were read. It also counts how much of the ranking is among a post's best 50, 100 or 200, and lists the largest tables. Counts only, it changes nothing. It serves the [design](../design/comments-kept.md) for a database that keeps only what is waiting.
- **Does ClickHouse have them?** `sb-analysis comments archived [--comments 300] [--rows 15000000]`, or the Job (`archiveReport.report: comments-archived`, `args: []`; it needs the ClickHouse login). It takes about 300 comments set aside from everywhere in the table and about 100 of the newest, looks them up in ClickHouse by ID and compares the texts here.
  - It counts, by platform and by how long ago the comment was written here: same text, another text, not there. "Not there" among those under 10 minutes only shows how far ClickHouse is behind. Later than that it needs a look before anything relies on ClickHouse.
  - For records of the same version it also counts those that differ from the one kept here, and in which fields.
  - It stops before `--rows` rows in ClickHouse and says how many weren't looked up. Counts only, and it changes nothing on either side.
- **The ranking job** (ingest role, every `rank_every`; replicas share it, `SKIP LOCKED`): a post goes on a work list (`analysis.comment_rank_todo`) when a comment's score changes, a comment is held, or a comment is deleted (a place frees up). The job takes the posts on the list, finds each one's top comments (deleted ones take no place), and:
  - stores and queues a held comment now among them, read as `top` (or `brand` or `hot` if that applies now);
  - moves a sample comment still waiting in the queue up to normal priority, with reason `top`.
  - sends the result of a sample comment read already once more, with reason `top` and a higher `analysis_version` (since 26 Dec, contracts v1.19.1). No AI call, and the reading itself is the same. Before, it kept `sample`, and whoever scales the sample to all comments counted one of the most liked for ten. The log line has them as `sample_sent_again`. At the update to that version (migration 00070) the posts with such comments from before go on the work list once.
  A comment once read stays read: dropping out of the top later changes nothing, also not its reason.
- **The budget:** the caps stay (`analysis.budget.daily_usd`, $60; each route's `daily_usd`, the comment route $40 in production). When the day's spend reaches `sample_budget_share` (0.8) of the day's cap, or a route's spend that share of its own cap (the comment route at $32), only that route's live items are claimed (urgent and normal priority: brand, hot, top and posts); sample comments (background priority) and [history](#history) wait for the next day. At a cap everything on it stops, as before.
- **The sample first** (`analysis.comments.sample_first`, off by default; since 2 Jan 2027, migration 00093): the same comments are read, in another order. Without it the sample gets only what the top comments leave, so on a day with too little money the one in ten that stands for all comments is what stays unread. With it, each batch round goes:
  1. the recent comments of the sample (`batch.recent_first`), whatever else they are read for, every platform alike, with up to `sample_budget_share` of the money open at that moment;
  2. the others always read: brand, hot, and top comments with a score of at least `top_later_below` (3);
  3. the rest of the sample, and the top comments below that score. They stay in the queue, and one that climbs comes forward with its post's next ranking. Until `budget.spread.late_from` they get money only while the route has spent less than `sample_budget_share` of what has opened.
  - Requests are filled up with a thread's other comments as before, but with those of line 3 only once the round has come to them.
  - Each round first puts the waiting top comments with few likes behind (log line `analysis: top comments with few likes put behind the others`). The first round after switching it on does this for all that wait.
  - **If the money never reaches line 3, its comments pile up.** Watch the whole queue against `backpressure.max_queue_posts`: once it is full, the sample's comments, new ones too, are left unread and the ranking stops. (From `max_queue` on only old ones are.) To stop that, they would have to be left out (`top_min_score`), which changes what is read.
  - **Off again:** the sample waits behind once more, and the top comments already put behind wait with it until they are read. `top_later_below: 0` keeps the sample first and puts no top comment behind.
- **Pages followed lightly** (the owner's D-232, since 2 Jan 2027; contracts v1.22.0): of their posts only some comments are fetched, and each says so itself (`selection`: `top`, the platform's own best, or `newest`). **Here they are comments like all others:** their ID decides whether the 1 in 10 takes them, brand, hot and top go first, and the rest is held unread (contracts v1.23.1; the version `9f565aa` left them out of the draw, and never ran with a light page).
  - **Why:** the drawn comments stand for the stored ones that nobody read, and these are some of them. Left out, the pages followed in full would speak for the quiet ones.
  - **No estimate about a post or a platform** may be made from them: nobody knows what was not fetched. The number of comments on the post is the truth.
  - **The page is followed in full again:** the collectors send its comments of 30 days once more without the mark. One that was read isn't paid for again.
  - **Rising words** ([the keyword list that grows](#the-keyword-list-that-grows-req-027)) count these comments too. On the day a platform's pages go light the counts fall a little without anybody talking less, so a platform goes in one step, on a day that is named before.
  - **Watch:** `sb_analysis_comments_light_total{platform,selection}` rises from the day the platform sends the mark.
- **Erasure (D-098):** an erased account's held comments stay, with their counts, under its replacement ID (the account is replaced in the held copy too). See [Erasure](#erasure).
- **To read it:** `sb-analysis stats` prints per platform and Iraq day the new comments read by reason and those held. Only the sample scales to all comments (×1/share); brand, hot and top reads are chosen, not random.
- **Watch:** `sb_analysis_comment_reads_total{platform,reason}` (new comments queued to be read, by reason), `sb_analysis_comment_counts_total` (comment counts received without their text); the log line `analysis: comments ranked`.
- **Off:** `always_top: 0` stops holding, ranking and reading `content.metrics.v1`; `always_brand: false` stops the brand reason for keywords (tracked entities named in a comment still make it urgent, as before, while `analysis.urgent.tracked_entities` is on).

## Every comment of a chosen set

For a project that must stand on all of its data: every comment under the posts of chosen accounts, or under chosen posts, is read (`analysis.comments.full`, off by default). The set is confidential: the command, the log, the metrics and the errors give counts only, and nothing here says whom it is for.

- **New comments** (`enabled`) are always read, with reason `hot`, through the batch API and before the sample. They wait for others of their post like the top ones (`batch.comments_wait`) and are paid from the comments' daily amount. The accounts don't become urgent.
- **Older ones** nobody has read, back to `days` (30), are paid from money of their own (`line.daily_usd`, `line.total_usd`; needs `history.newest_first`). They go at batch prices, behind everything new, the posts with the newest comments first. Comments set aside unread are taken, and comments and posts of the set that wait far back in the queue.
- **The line comes on top of `budget.daily_usd`** and stops by itself at its total. What still waits in the queue then goes back to where an old item waits.
- **What is read stays read.** An entry taken out of the set ends the reading of its comments from then on; the sample applies to them again.
- **Not covered:** comments without text, and, unless `fetch` is on (below), comments that only ClickHouse has. With `comments.pieces.drop` on, only what is still held here is found when an account or a post is added. What was found then stays here until it is read, whatever leaves for ClickHouse, or until it is older than `days`.

Steps:

1. Fill the set. One `account <id>` or `post <id>` a line, with the IDs as on the topics (`fb:post:1`). Runs add and never double; `--replace` makes the list the whole set. A wrong or an empty list changes nothing. While the switch is off this does nothing else.

   ```
   sb-analysis full-read add < list
   ```

2. Count: by platform, what is read, what isn't, and what it costs at batch prices, once and a day. Nothing is read by it.

   ```
   sb-analysis full-read count
   ```

3. Switch on `config.analysis.comments.full.enabled: "true"`, and for the older ones `config.analysis.comments.full.line.daily_usd` and `total_usd`. The ingest role looks through the accounts within minutes (a new entry too, no restart) and puts at most 10,000 at a time in the queue.
4. Watch `sb-analysis stats` ("line for the set read in full"), `sb_analysis_full_line_today_usd`, `sb_analysis_full_line_left_usd` and `sb_analysis_full_read_waiting{where}`: at 0 everything of the last `days` is sent. Then run the count again.

**Clients' own pages by themselves:** `config.analysis.comments.full.own_pages: "true"` (off by default; needs `full.enabled` and `client_sources.enabled`, not `client_sources.apply`). Every page that one of the portal's organisations lists as its own then belongs to the set, for as long as it is listed. Pages that an organisation only watches don't, and nothing becomes urgent by it.

- **Count first,** also each time a client is added: it prints what these pages' new comments cost a day. A large page's comments are paid from the comments' daily amount, before the 1 in 10 of everybody else.

  ```
  sb-analysis full-read count --own-pages
  ```

- A new page counts within two minutes, without a restart. Its older comments are read only if `line` has money.
- A page that is no longer listed, or whose organisation is closed, leaves the set; what waited on its list is taken off. What was read stays read.
- `full-read add --replace` and `clear` change only the set filled by hand.

**Older comments that only ClickHouse has:** `config.analysis.comments.full.fetch: "true"` (off by default; needs `full.enabled` and `comments.pieces.check`, whose login, hour's rows and lock it uses). For a page that joins the set after its comments have left for ClickHouse, and for comments from before this database.

- **What it does:** once for each account and post of the set, comments with a text are looked for in ClickHouse, published in the last `days`, month by month from the newest. Those that were never read, neither here nor there, go into the queue with reason `hot`. What was read or deleted doesn't come back.
- **Money:** only `full.line` pays them. Without money in the line nothing is looked for. The set's comments that are still here come first: it starts once `sb_analysis_full_read_waiting{where}` is 0, and at most 10,000 wait in the queue at a time.
- **Count first.** It reads the days' comments of the set's platforms in ClickHouse once, and prints for each platform how many are there, how many of them here, and what the rest costs at most. Comments that were read and have left since are among the rest, so the real cost is lower. Run it in the analysis pod, which has the login.

  ```
  sb-analysis full-read count --gone
  ```

- **Speed:** it uses at most about half of `pieces.rows_per_hour`, so that the pieces get their look too. No index there leads to a page's comments, so a platform's month is read once for all new pages together. Add pages in one go rather than one by one.
- **Watch:** `analysis: set read in full: comments that aren't here looked for in ClickHouse` in the log (counts only), until `done=true`; `sb_analysis_full_read_queued_total{from="clickhouse"}`. `analysis.full_read_searches` keeps how far each search has come; after a restart it goes on there.
- **Afterwards** all comments of the page are known here from `days` before the search on, so `resend` (next) covers the drawn ones of that time as well.
- **Way back:** `"false"`. What is in the queue is still read from the line. On again, it goes on where it stopped. A page that leaves the set and joins again is looked for anew, and nothing is read twice.

**Drawn comments stand for no others any more:** `config.analysis.comments.full.resend: "true"` (off by default; needs `full.enabled`). A comment that was drawn for the 1 in 10 before its page joined the set carries the reason `sample`, and whoever scales the sample counts it for ten. Once the others of its post have been read too, that counts them twice. With `resend` it goes out once more with reason `hot` and a higher version, without an AI call.

- **Which ones:** reason `sample`, under an account or a post of the set, when no other comment of the post waits any more: none on the set's list, none far back in the queue. Nothing is sent while one waits.
- **Which ones stay `sample`:** those from before all comments of the page were known here: more than `days` before the page was added, or set aside in a piece that had gone to ClickHouse by then (`analysis.full_read_from`), unless `fetch` has looked for the others there. Also those as old as a comment of their post that got too old to be read (`analysis.full_read_gaps`).
- **When:** as the accounts are looked through: after a start, for a new entry at once, and every 24 hours. The log line `analysis: set read in full: looked for comments nobody has read` says how many (`drawn_sent_again`).
- **How many:** `sb-analysis full-read count` ends with them, once the service has looked through the accounts.
- **Before the old list goes:** have this version run for some minutes before `pieces.old_list.drop` goes on. At its first look it notes which comments stayed unread, and it can only see those still here. `resend` itself can follow later.
- **Turned off,** what went out as `hot` stays `hot`. With `full.enabled` off, what was noted is forgotten and starts anew.

`sb-analysis full-read clear` empties the set. An erased account leaves it; its posts stay in it under the replacement (D-098).

**No field says "read for the set".** Reason `hot` marks only the comments that nothing else would have read. A report on the set counts each read comment under its posts once and never multiplies as it does with the sample.

## Held comments leave for ClickHouse

`analysis.comments.pieces.check` and `.drop`, both off by default (since 27 Dec; [design](../design/comments-kept.md)). They need `pieces.enabled` and the running service's own ClickHouse login, from the Secret named in the chart's `clickhouse.secret`. Only the rollup role gets that login.

- **`check`:** every 10 minutes the rollup role looks for pieces whose time was over `keep` ago (6h) and, with the keyword discovery on, whose day has been counted. It looks their comments up in ClickHouse by ID and counts them:
  - `same`: this very text;
  - `newer`: a later record of the comment;
  - `other`: only another text;
  - `missing`: not there.

  Without `drop` each piece is looked up once and stays. The counts are in `analysis.comment_hold_pieces`, in `sb_analysis_held_comments_checked_total` and in the log.
- **`drop`:** a piece is looked up and then dropped whole. The comments that are `other` or `missing` first move to the newest piece, so they are looked up again with that one. If they are more than 5% of the piece (and more than 1,000), nothing moves and nothing goes: ClickHouse is behind or something is wrong, and it is looked up again 3 hours later.
  - The first piece, the list from before the pieces, isn't touched by this: see "The old list".
  - Dropping waits at most 3 seconds for the table and tries three times; otherwise the next run does it. If a run stops halfway, the next one finishes it. A piece with more comments in it than were looked up goes back into the table.
  - Kept from a dropped piece: that a comment was deleted (its rank's score is -1), the time of comments whose picture still waits, and how many were left out, by platform.
- **One that climbs later:** a comment among its post's top ones that isn't here any more goes on the list `analysis.comment_fetches`. Every 15 minutes it is fetched from ClickHouse by its ID, up to 90 days back, and read as `top`. Not found: tried again after 10 minutes, 1, 6, 24 and 72 hours, then no more.
- **Rows read:** at most `rows_per_hour` (600 million) an hour, both together. When they are used up, the next hour goes on where it stopped.
- **Turning it on:** first `check` alone for a day. `other` and `missing` should be close to 0. Then `drop`, only after the platform's daily copy of ClickHouse has been read back.
- **Turning `drop` off** stops the dropping. What has gone is in ClickHouse alone and doesn't come back by itself.
- **The old list** (`pieces.old_list.check` and `.drop`, both off by default): the comments held before the pieces, all in `comment_holds_first`.
  - **`check`** needs `pieces.check`. It looks the whole list up once, in runs of 5 minutes and within `rows_per_hour`, and only counts. That takes hours. The log says how far it is (`looked up in ClickHouse so far`); a restart begins again. Its counts are the row of `analysis.comment_hold_pieces` with the year 1.
  - **`drop`** needs its own `check` and `pieces.drop`. It begins once a piece after the old list has gone, looks the whole list up again and drops it whole, by the same rule as a piece: what ClickHouse lacks moves to the newest piece, and with more than 5% or more than 500,000 of them nothing goes. Then it is looked up again a day later. After a `check` whose counts are within that rule it doesn't wait: the lookup right before the drop begins as soon as the two switches are on and a piece has gone. While somebody reads the table it waits and tries again each minute, without another lookup.
  - Its disk is free at once. Turn it on last, and only after the platform's daily copy has been read back.
  - After it has gone, leave both on or off: there is nothing left to do.
- **What waits to be read stays:** comments over the day's limit of the tracked names, and those of the set read in full that wait for its money. They move to the newest piece when their own goes, and are in `moved`.
- **Tracked names:** `tracked_names.apply` and `drop` can be on together. A new comment is read as it comes. Only the look back (`tracked_names.held_days`) finds no more than what is still here, about a day; `held_days: 0` turns it off.
- **Alert `AnalysisHeldPieceStays`:** a piece is still here a day and a half after its time (its end and `keep`; up to about 19 hours are normal, as the nightly count comes first). Look at the rollup role's log: `it stays` gives the counts, `loop=comment-pieces-check` the error (login, network, a query over its limits). If there is neither, the keyword discovery hasn't counted that day (`analysis.keyword_discovery_days`). Nothing is lost; the database grows until it is solved.

## Read comments leave for ClickHouse

`analysis.comments.read_leaves.check` and `.drop`, both off by default (since 27 Dec; [design](../design/comments-kept.md)). `check` needs `pieces.check` (the same login, `keep` and hour's rows); `drop` needs `check`, `pieces.drop` and `analysis.audience.enabled`. Posts never leave.

- **`check`:** every minute the rollup role goes on with its pass over all comments that were read, at most 5 minutes at a time. It takes those that came over `keep` ago (6h), whose day has been counted by the keyword discovery, and that wait for nothing: not in the queue, not failed, no picture waiting. It looks each up in ClickHouse and counts it (`sb_analysis_read_comments_checked_total`):
  - `there`: the comment with this text (or a later record of it) and this very reading;
  - `no_comment`: not there, or only with another text;
  - `no_reading`: the comment is there, its reading isn't.
- **`drop`:** what is `there` goes at once, 5,000 in a transaction: the comment, its readings, its mentions and its place in the index. In the same transaction its share goes into the carried totals (`rollup_…_daily_left`, `topic_uses_left`), and what must be remembered into the comment network. The rest stays and is looked up again in the next pass.
- **A pass** begins when the keyword discovery has counted another day, or 12 hours after the last one began. `analysis.read_comment_passes` has a row for each: how many were looked up, found and removed, and how many of the last 3 days ClickHouse lacked (`recent_open` of `recent`). The log says when one has ended.
- **One that comes again** with the same text isn't stored, held or read again: `check` alone already makes the intake ask for that. **So `check` stays on for good once anything has left;** without it such a comment is paid for twice.
- **Turning it on:** first `check` alone for a day. `no_comment` and `no_reading` should be close to 0 for new comments. Then `drop`, only after the platform's daily copy of ClickHouse has been read back, and after `pieces.drop` has run well.
- **Turning `drop` off** stops it at once. What has gone is in ClickHouse alone and doesn't come back by itself.
- **The first passes** have everything read since December before them. Rows come free for new ones, but the tables don't shrink by themselves: PostgreSQL gives disk back only from their end. `REPACK` would ([A shorter ranking](#a-shorter-ranking)), as a decision of its own.
- **Alert `AnalysisReadCommentsStay`:** the last whole pass began a day and a half ago, or ClickHouse lacked more than 5% of the last 3 days' comments. The rollup role's log has the error (`loop=comments-read-check`: login, network, a query over its limits). Without one, look at the last passes: many `no_reading` means that results don't reach ClickHouse (the platform's writer of `analysis.result.v1`; the topic keeps 7 days), many `no_comment` the same for `content.comment.v1`. Nothing is lost here; the database grows until it is solved.

## Reading older comments after the share went up

`analysis.comments.read_back.since` ("", off by default; since 27 Dec; [design](../design/comments-kept.md)). When `sample_share` goes up, new comments are read at the higher share by themselves. This reads the older ones it takes in as well, from ClickHouse, since they have left the database. It needs `pieces.check` (the ClickHouse login and its `rows_per_hour`).

- **Before the share changes:** tell the platform. The portal knows by the same rule which comments are in the sample (`InCommentSample` in the contract).
- **What it reads:** comments with a text seen since the day `since` (such as `"2027-01-31"`), that the sample takes in now and that were never read. Left out are those that are here as read, those that have left as read, those with any reading in ClickHouse (also November's), and deleted ones. They are read as `sample`, behind the comments that are always read.
- **What it costs:** what reading a comment costs, for each of them, out of the same daily amount as other old text. Going from 10% to 20% adds as many comments as were read of the sample since that day. It goes on only while fewer than `below` (100,000) comments wait for their reading, so live comments don't stand behind a long queue. With a queue that is always longer nothing happens.
- **How far it is:** one row for each share and day in `analysis.comment_read_back`: the month and platform it is at, how many comments it looked at, and how many of them were `known`, `missing` or `read`. It goes from this month back to the one of `since`, 2,000 comments at a time, and goes on after a restart. With `done_at` set it is finished and doesn't run again. Another share or another day is a new search; what was read by then is left out.
- **Turning it off:** `since: ""`. What was handed over is still read.

## Old comments off the waiting list

`analysis.comments.old_waiting.check` and `.set_aside`, both off by default (since 2 Jan; [design](../design/comments-kept.md#old-comments-that-wait)). Old comments (`history.after`) for whose reading no money is left keep the list full: on 2 January they were 5,954,112 of 7.8 million. They go back to the comments held unread, where the other nine in ten are. Posts stay.

- **`check`** needs `pieces.check` (the ClickHouse login and its `rows_per_hour`), `comments.always_brand` and `tracked_names.enabled`. Once a week it goes over all old comments waiting, looks them up in ClickHouse and **only counts**. Each run writes one line, `analysis: old comments waiting looked up in ClickHouse`, with the pass's counts so far; `ended=true` is the whole pass:
  - `there`: would go back. ClickHouse has the comment with this text, or a later record of it;
  - `missing`, `other`: ClickHouse lacks it, or has another text. It stays;
  - `pages`: on a page that a client has or watches, or of the set read in full. It stays;
  - `named`: names a client's brand, or any name of the portal's list. It stays;
  - `busy`: on its way to the AI, read before, failed before, or its picture still waits. It stays for now.
- **`set_aside`** needs `check`, `backpressure.hold_comments` and an empty `read_back.since`. The same pass, once a day, and what is `there` goes back at once: 5,000 in a transaction, then a `pause` (10s). `moved` in the line counts them. A comment that changed or was claimed since the lookup stays.
- **Which pages:** those of `client_sources` and of the portal's own list, though `client_sources.apply` may be off, `urgent.hot_accounts`, and the set read in full; a Facebook page in both forms of its ID. Until the portal's names have come nothing is looked at, and the log says so. A brand's word that is also a common word doesn't count, as with `always_brand`; a name of the portal's list always does.
- **While it is on,** an old comment of the sample that comes is held at once, and an old post's top comments wait as with a full list (`hold_old_top`). Otherwise the list would fill again behind it. On the pages above, and with a name, both are read as ever.
- **When it doesn't run:** from `rest_from` to `rest_until` (03:15 to 06:30 Iraq time).
- **How long:** in a test with 400,000 rows, 50,000 were looked up in the database in 1.1 seconds and 5,000 went in 3. With the pause that is about 1.4 million an hour, so 4 to 5 hours for 6 million. ClickHouse's part isn't in it: `rows_per_hour` can make it longer.
- **The ways back:** nothing is deleted without a copy, and both were tried on made-up rows, with the held comment still here and after its piece had gone.
  - Old posts' top comments: `set_aside: false`. Their posts are on the list of `analysis.comment_rank_later` and are ranked again, 2,000 at a time, while the list has room. One that isn't here any more is fetched from ClickHouse.
  - The sample: `set_aside: false` and `comments.read_back.since` with the day to begin from ([above](#reading-older-comments-after-the-share-went-up)).
- **Turning it on:** first `check` alone, until a line with `ended=true`. Then `set_aside`, only after the platform's daily copy of ClickHouse has been read back and after `pieces.drop` has run well.
- **How far it is:** `analysis.old_comment_passes` has a row for each pass.

## Posts that wait for a second reading

Nothing is judged twice (the owner's D-234). Old posts that were read and whose text changed then, such as YouTube videos whose description came after their title, wait for a second reading behind everything new: 194,895 on 2 January 2027, about $17.

```bash
sb-analysis second-readings
```

It prints per platform how many posts wait, how many of them were read already, and how many of those are old and wait only because their text changed. It changes nothing.

```bash
sb-analysis second-readings --platform yt --apply
```

This takes that platform's last column off the list, 1,000 at a time. **Only the entries on the list go: the posts and their readings stay as they are.** What stays on the list too: a post that isn't old, one that the AI has at that moment, one that waits for another reason (`reanalyze`), and one that was never read.

- **What is lost:** the changed text isn't judged. Of a YouTube video that often means its description, where the title alone was read.
- **The way back:** `sb-analysis reanalyze --platform youtube --since ... --until ...` with `--dry-run` first. It costs what was saved.
- **New ones** still come: a description that arrives after `batch.title_wait`, and edits.

## A shorter ranking

`analysis.comments.ranks.keep` (0, off by default; since 27 Dec; [design](../design/comments-kept.md)): `analysis.comment_ranks` keeps the counts of each post's best comments only, planned are 100. It must be at least `always_top`. It needs no ClickHouse login and none of the switches above. **The owner said yes to it on 1 January 2027**, for each post's best 100, once the copies are made and checked. Nothing is looked up in ClickHouse before a row goes.

**With `top_min_score` above 1 only on a version from 2 January 2027 or later.** Before, the same setting also said which counts are kept: at 3 the comments with one or two likes would have left the ranking even among a post's best 100.

- **What gets a row:** a comment with a like or a reply that is among its post's best `keep`. About 70 % have neither and get none. A higher `top_min_score` changes what is read, not what is kept; only 0 keeps those without any, too.
- **What goes:** the ranking takes out what fell below the best `keep` of the posts whose counts changed. Once a day the rollup role goes over all posts (1,000 at a time, half of the time waiting, so that the others get their turn) and does the same there. With `days` (35; 0 = never) it also takes out a post none of whose comments was counted for so long. A deleted comment's mark (score -1) stays.
- **What is lost:** nothing that isn't in ClickHouse: a row holds a comment's likes and replies, and `comments` and `metrics` there have every observation. No comment and no reading is touched. A comment counted again gets its place by its new counts.
- **Turning it on:** set `keep: 100` once every pod runs a version that has the setting. The table then stops growing with every comment (by about 5.7 GB a day on 27 Dec).
- **The first pass** has every comment counted since December before it. In a test 27,000 rows went in a second, so 150 million would take about 3 hours with the waiting. The log says `ranking trimmed to each post's best comments` with the number of rows; `sb_analysis_comment_ranks_trimmed_total` counts them. A restart begins the pass again, which then finds less.
- **Turning it off** is safe at any time: every comment counted from then on has its row again. Those that went come back only with their next counts.
- **The disk:** the rows' room is used again, but the file doesn't shrink. PostgreSQL 19 can rewrite a table while it is used: `REPACK (CONCURRENTLY) analysis.comment_ranks`. It needs free disk of the new table and its indexes, a free replication slot of its own kind (`max_repack_replication_slots`) and a login that may maintain the table. It can't run inside a transaction, and VACUUM waits meanwhile. It locks the table for everybody only at the end, for a moment. Read from PostgreSQL's documentation, not tried here; when and whether is the platform's decision, after the first pass.

## Media

`sb_analysis_media_ttl_at_risk > 0` means files are within 6h of deletion (`delete_after`). Files deleted before analysis are lost for it: fbs logs `ttl_expired`.
- **`sb_analysis_media_ttl_at_risk_new`** counts the files that are meant to be read: those of posts and comments that aren't old, and followed pages' own pictures. The alert looks at this one: old files are left on purpose when the money doesn't reach.
- **`sb_analysis_media_ttl_at_risk_accounts`** counts other accounts' own pictures, nearly all commenters'. They were in `_new` until 1 Jan 2027: 1.9 million a day expire, so the alert was always on.
- **Which they are:** `sb-analysis stats` prints, per platform, the files due within 12 hours and those deleted before they were analysed, by new or old posts, comments and accounts.
- Scale `analysis-media`, or raise `analysis.media.workers`.
- `failed_permanent` acks for videos with "ffmpeg not found" mean the media workers run the default image: use the media image `sb-analysis-media:dev` (`make docker-analysis-media`; Compose: `SB_ANALYSIS_IMAGE=sb-analysis-media:dev`).
- **What is analysed:**
  - fbs's media: `analysis.media.kinds` lists the kinds analysed;
  - the contract's media: `analysis.media.contract_kinds` lists the type/role pairs analysed (default: images and videos that are the content or an attachment, cover images, profile pictures and banners, and YouTube's video thumbnails). A pair can name one platform: `youtube:image/thumbnail`.
  - **Profile pictures and banners** (the owner's D-061, 13 Nov) of monitored pages, accounts and channels only (`analysis.media.monitored_roles`): an account is monitored here when it is the source of a stored item (its posts are collected; a commenter never is). **fbs's own media too, since 25 Dec:** fbs announces commenters' profile pictures on `fb.media.ready.v1` since 20 Dec (D-097), and until then each got a paid description. A Facebook account counts under both forms of its ID (`fb:account:<n>`, `fb:page:<n>`). Others are acknowledged (fbs's as `PROCESSED`, without analysis) `SKIPPED` with `policy:not_monitored`, `monitored_wait` (2h) after they arrived: a followed account's own picture can come before its first post is stored, and until 23 Dec it was skipped for good. Meanwhile they count as `waiting_for_account` and in the pending files. Their request says what the picture is, and to describe it, read its text and logos, and never say who a person is or guess personal traits. They feed the client's page labels; a lawyer's review comes before any client sees them (the owner, 13 Nov).
  - **Thumbnails:** YouTube's only (its videos aren't handed over, so the thumbnail is the video's only picture), at `thumbnail_max_side` (512 px); other platforms' are skipped, as their videos are analysed themselves.
  - A file whose owner is an account (its picture or banner), audio or playlist doesn't wait for its owner: only posts and comments are stored.
  - Others are acknowledged without analysis: `PROCESSED` on fbs's topic (as before), `SKIPPED` with reason `policy:type/role` on the contract's.
- **The contract's acknowledgements** (`content.media.processed.v1`):
  - each carries the consumer `sb-analysis`, an `event_id` of its own, and the platform code;
  - skips and failures carry a short `reason` (`policy:sticker/attachment`, `too_large`, `undecodable`, `gone`, `no_ffmpeg`, `route_disabled:image`, `refused:<model>`, `erased_subject`), with the details in `error`.
- **Identical files:** a contract file whose SHA-256 was analysed before, under another media ID, reuses that analysis. No download and no provider call; `media_analyses.reused_from` names the source.
- **Files deleted first** (`content.media.deleted.v1`): a job still waiting is closed (`media_jobs.state = 'gone'`) and not acknowledged.
- **While the budget is paused** (`sb_analysis_budget_paused` 1), media waits too: image and video calls are paid. A job finds the day's (or its route's) cap already spent before its file is fetched, and goes back to the queue for 10 minutes without losing a try, while its deadline keeps running; the worker takes the nearest deadline first. Before 11 Nov the file was downloaded and decoded first, every 10 minutes, for nothing. Per-route caps (`analysis.routes.<route>.daily_usd`) can keep room for `image` and `video` within the daily cap.
- **A file announced before its post waits for it** (since 11 Nov; the platform). While ingest is paused, or when a collector announces the file first, its post (or comment) isn't stored yet. The post's text and captions belong with the analysis, and captions spare Whisper.
  - Such a job goes back to the queue without losing a try, before its file is fetched, and counts in `sb_analysis_media_total{outcome="waiting_for_post"}`.
  - Storing the post wakes it (ingest, at once). It also looks again every 6 hours, in case a wake was missed.
  - It goes ahead without its post `analysis.media.owner_wait` (168h: Kafka keeps 7 days) after it arrived, or `owner_margin` (12h) before its deadline, whichever comes first. `owner_wait: 0` turns the wait off.
  - So a TikTok file (72 h deadline) waits at most 60 hours for its post.
  - An identical file analysed before is reused only once its own post is stored, so the copy is dated by its own post.
  - **A comment outside the comment sample** (`analysis.comments.sample_share`) is counted, never stored, so its files don't wait for it (since 13 Nov): they are analysed at once, without its text. At start the media process makes the comments' waiting files due again (`analysis: comments' media woken`).
- **Instagram's small list picture** (since 2 Jan 2027; off: `analysis.media.list_pictures`). A post stored from its account's list has its text at once, but its picture only with its page, about a day later. With igs's `ig.list_first.pictures` the small picture of the list (640 pixels) comes with the post, as a file of its own (`variant` `list`). Without our setting both are paid for.
  - **On:** the first of the two that is read is read for both, whichever it is. The other takes over the result (`sb_analysis_media_total{outcome="reused_list"}`), or waits while the first is read or in a batch (`waiting_for_twin`). Each keeps a result of its own on `analysis.media.v1`, as with the same file twice.
  - **Faces** are looked for in the large one alone: on the small ones many are under `min_face_px`. That costs nothing but the download. A post whose page is never read gets no faces.
  - **A carousel** has both for itself. Its first picture is the same file as the large one, so it isn't paid for either; the others are read as ever.
  - **Reels and videos:** their small picture has the role thumbnail. Those of Instagram aren't read (`contract_kinds`) and are acknowledged at once (`policy:image/thumbnail`); the video is read when it comes.
  - **How they are told apart:** the announcement doesn't say which files show one picture, so the two media IDs are worked out from the post's ID, as igs makes them (`core.ListPicture`). If igs ever made them in another way, both would be paid for again, and `reused_list` would stay at 0.
  - **Order:** this setting first, then igs's. Turning it off loses nothing.
- **Pictures only of comments that are read** (the owner's D-217; off: `analysis.media.chosen_comments.enabled`). Of 11,428 TikTok comment pictures the AI was paid for on 1 Jan, 8,792 were on comments whose text it never reads.
  - **Rule:** a picture on a comment goes to the AI only when its comment is chosen for reading (one of its post's top comments, of the sample, naming a brand, of a chosen page): a comment stored here. Any other is acknowledged `SKIPPED` with reason `policy:comment_not_chosen`, and its collector deletes the file. `platforms` says where it holds (`tiktok`); videos on comments aren't touched.
  - **It waits first, `wait` (24h) after it arrived:** its comment may come after it, or climb into the top later, and once the picture is acknowledged its file is gone within minutes. Of 5,981 top comments with a picture (TikTok, three days), 53 in 100 were chosen within 6 hours of the picture and 96 within 24. TikTok keeps a file for 72 hours. Waiting costs nothing but the file's place in storage: about 9,000 pictures wait at a time, each is looked at every six hours without fetching its file (about 25 a minute in all), and taking the next file stays under 20 ms with them (measured). A comment of the sample that isn't stored yet is waited for as long as any post (`owner_wait`, at most until `owner_margin` before the deadline).
  - **Its turn:** a picture whose comment was chosen more than `media.recent_first` (6h) after it arrived comes after the new files, nearest deadline first. A quarter of the turns goes to files in their last 12 hours, so it is read before it is deleted while the day has money.
  - **Chosen later:** storing the comment makes its picture due at once, also one acknowledged before whose deadline is still ahead. If the file is deleted by then, the comment is read by its text alone, and that isn't a failure.
  - **Still free, so still done:** faces in such a picture are looked for before it is acknowledged, and a file that was read before under another comment gives its result again.
  - **QR codes and text** in the pictures left out are no longer read.
  - **When it is switched on,** the pictures already waiting longer than `wait` are acknowledged at their next look.
  - **To see it:** `sb_analysis_media_total{outcome="comment_not_chosen"}` is the saving, a call each; beside it `waiting_for_choice` (looks, not pictures) and `comment_chosen_late`. `sb-analysis stats` lists the reason by platform. To go back: `false`; the next pictures are read as before, those acknowledged meanwhile are not.
- **Files of posts and comments before accounts' own pictures** (since 1 Jan 2027; no setting; migration 00087). A claim takes a commenter's picture only when no file of a post or comment is due, whatever the age of either, old posts' files included. Only a followed page's own picture goes before (`media.pages_first`).
  - **Why:** in 24 hours 11,599 files of posts and comments were deleted unread. The quarter of the claims for files in their last 12 hours went to the nearest deadlines, and those were always commenters' pictures.
  - **A file that waits** (for its post, for the budget, in a batch) isn't due, so it holds nothing back: meanwhile commenters' pictures get their face check, which costs no money. Once no post's file was due, a worker process looks for one again after 5 seconds.
  - **Expect more commenters' pictures to expire** while posts' files fill the workers' time: `sb_analysis_media_ttl_at_risk_accounts`.
  - **An older version** works with the new indexes, but slower: its own two are gone.
- **Which files first** (since 13 Nov, the owner's D-060): with `media.recent_first` (production 6h; off by default), files announced in that window are claimed first, newest first, and the rest after them, nearest deadline first. A quarter of the claims (`deadline_share` 0.25) go first to the files in their last 12 hours (`deadline_within`), so those aren't starved while new files arrive faster than the workers take them. With it off, every file goes nearest deadline first. Before, with more files than the budget allows, every file analysed was a day or more old. While the image cap is spent the order makes no difference: nothing is claimed.
- **Old posts' files after new ones** (since 25 Dec; no setting, only with `media.recent_first`; migration 00065). Before, a new post's picture that had waited for the budget longer than `recent_first` stood in one line with all the old posts' pictures.
  - **How:** at its first look, a file whose post or comment is history (`analysis.history.after`) is marked (`media_jobs.history`), its faces are looked for, and it goes back, due at once (`sb_analysis_media_total{outcome="history_marked"}`). Every claim above takes unmarked files only. A marked one is taken when no unmarked file is due, nearest deadline first.
  - **So old files get what is left.** When new files use up each hour's money, old ones are deleted by their collector unread. Their faces were looked for.
  - **`media.deadline_old`** (off by default, since 26 Dec) lets `deadline_share`'s claims take old posts' files too. For days with money for more than what is new: without it an old file in its last hours still waits for every new one. History's part of the cap (`media.history_share`) holds for them as before.
  - **A file whose post's date isn't known, and an account's own picture, count as new.**
  - **A file past its deadline** is looked up in storage before it waits for the budget again. When its collector has deleted it, the job is closed (`gone`). Before, it came back every hour.
- **Old posts' pictures at half price** (since 26 Dec; `media.batch.enabled`, off by default; migration 00069). The pictures of old posts and comments (`history`) go through the provider's batch API: half the price, the answer within 24 hours, mostly within one. New posts' pictures, accounts' own pictures and every video go in real time as before.
  - **Newer pictures too** (`media.batch.after`, since 30 Dec; `0s`, off, by default): with `6h` a picture whose post is 6 hours old or more goes into a batch, and one without a stored post (an account's own) once it has waited that long. News stays in real time. On 29 Dec all 4,805 pictures read went in real time at $0.63 per 1,000, most of it for the prompt, which has grown to about 28,000 tokens with the 478 topics; no old post's picture got its turn. The longer the prompt, the more a miss costs: at this length a batch is no cheaper once more than about 1 request in 5 misses the cache.
  - **Videos too** (`media.batch.videos`, since 1 Jan; off): by the same rule, `after` included. A video's frames, faces, codes and speech are done here first, as ever; only the paid description comes with the batch, usually within an hour. Videos and pictures share a batch. With `after: 1h` a video of a post under an hour old still goes in real time. The descriptions of videos cost about $6 on 1 January, so at most about $3 a day less (an estimate; speech costs nothing either way).
  - **How:** a worker prepares the picture as always (its faces, its QR codes, its size) and writes the request into a file on the scratch disk, never keeping a batch in memory. The batch is sent when it holds `max_requests` (500) pictures or `max_bytes` (64 MiB, about 250 pictures at 1,024 px), or `max_wait` (5m) after its first one. While `max_open` (30) batches wait for their answers, no picture goes into another (`batches_full`), except one within 2 hours of its deadline.
  - **Deadlines:** until its batch is accepted, a picture its collector deletes is `gone` as before. Once accepted it is safe: the provider has it, the job stays, and its result is stored. It is acknowledged only then.
  - **The state of such a job:** `pending`, with `batch_request` set and a lease of `batch.lease` (26h). It counts neither as pending nor as near its deadline: `sb_analysis_media_in_batch` and the line "in a batch" in `sb-analysis stats` have it, `sb_analysis_media_batches_open` the batches.
  - **The money:** a picture counts against the day's and the route's cap from the moment it is in a batch, at what the last day's cost, or before there is a measure at half the real-time cost with 3 in 10 requests missing the cache. `history.budget_share` and `budget.spread` hold as before.
  - **What it really saves** depends on the prompt cache. The prompt is about 7,700 tokens a request; read from the cache it costs almost nothing, written to it again (a miss) about $0.44 more per 1,000 pictures. In batches the provider gives hits on a best-effort basis, usually 30 to 98%. At 90% a picture costs about $0.24 per 1,000, at 80% about $0.28, and below about 57% it is no cheaper than in real time ($0.38). `sb-analysis stats` shows both under the requests by route and lane: `image/batch` with its cost per 1,000 and its cache reads and writes per request. If the batches turn out no cheaper, turn them off. **Measured on 26 Dec** (the master, 11:14 and 13:15): $0.19 per 1,000 against $0.39 in real time, half, with the prompt read from the cache in nearly every request and none failed.
  - **No usable answer** (an error, none, or one that can't be read): the picture is read alone in real time, with all its tries (`batch_failed`). A batch that can't be sent gives its pictures back without a try lost, after 2 or 10 minutes.
  - **The same picture again** while the first is in a batch waits 30 minutes at a time (`waiting_for_twin`) and takes over its result.
  - **Turning it off loses nothing:** no picture goes into a new batch, the one being filled is sent, and those sent are collected as long as the `media` process runs. **Before going back to a version older than this one**, turn it off and wait until `sb_analysis_media_in_batch` is 0: an older version doesn't collect them, and would read those pictures again, paid twice, 26 hours after they were sent.
- **The platforms take turns** (since 25 Dec; no setting, only with `media.recent_first`): a claim of a post's or comment's new file takes the newest file of the platform whose turn it is. Before, it took the newest of all, so the platform announcing the most got nearly all the work and the money.
  - **Profile pictures and banners** (`role`) have turns of their own, once no post's file is due. Until 1 Jan 2027 they had a fifth of these claims.
  - **A turn whose platform has nothing new** goes to the next, so no time and no money is lost.
  - **Equal turns, not exactly equal money:** a video costs more than a picture, and each route has its own cap. `sb-analysis stats` prints what the picture and video routes spent by platform today, under "spend today".
  - The quarter of the claims for files near their deadline, and the files announced before `recent_first`, go by deadline as before, whatever the platform.
- **Pages' own pictures first** (since 26 Dec; `media.pages_first`, off by default; migration 00071): the profile picture or banner of a page (an account with a stored item) is claimed before every other file. Otherwise it stands in one line with all commenters' pictures, which look the same until their account is looked up, and of which there can be over 100,000 an hour.
  - **How:** such a picture is marked (`media_jobs.page`) as it is announced, when its account has a stored item already. One that came before its page's first post waits `monitored_wait` as before, and is marked and due at once when that post is stored.
  - **The order alone changes:** no picture is read more or less, and the caps hold as before. A page's picture that waits for the budget isn't taken before its time.
  - **To see it:** `sb_analysis_media_page_pictures_total{event}`: `moved_up` (waited among the commenters', then its page's first post came), `taken` (claimed before the others).
  - **Files that posts wait for** go the same way, with `media_context.wait` on ([which ones](#posts-wait-for-their-pictures-and-videos)).
  - **After switching it on,** pictures already waiting are marked with their page's next stored post or comment.
  - **What it costs:** under 1 ms a claim with 300,000 files waiting (measured here).
- **A post's cover with its video** (`media.video.with_cover`, since 1 Jan; off). On TikTok every video post comes with a cover, and each was read in a request of its own: 9,714 in 24 hours for about $2.90, nearly all of it for the instructions. On, the cover goes into its video's request as one more picture, at `image_max_side`, and the request says which one it is.
  - **Why it isn't just left out:** in 33 of 100 posts the cover had a name that the video's result lacked (the platform's count of 6,000 posts, 1 January).
  - **What changes:** what the cover shows, its text included, is in the video's result (`p5+cover` in the database); the cover has none of its own, and is acknowledged `SKIPPED` with `read_with_video`. Its faces stay its own, and its QR codes go to the video's result.
  - **It waits for the video** at most 24 hours, and not in the last 6 hours before its deadline. It is read alone, as before, when the video was given up, skipped or read before the cover came, when none is announced within an hour, and when the post has photos.
  - **Before switching it on,** measure what the cover still gives: `archiveReport.report: covers`, `archiveReport.args: ["--posts", "150", "--max-usd", "1"]`, `archiveReport.resources.limits.memory: 2Gi` (or `sb-analysis media-compare covers` in the media pod). It reads posts whose cover and video both wait, apart as today and together in one request, twice each: about 900 requests, at most $1 of the day's budget (probably under $0.50), in about 15 minutes. It stores no reading, leaves the files in the queue and prints counts only. It judges names on our list and topics: of what a reading of today gives, and of what only the cover gives, one request must give as much again as another reading of today does, within the noise. What is said in the videos is in none of the requests, so the share of names that only the cover has comes out higher than in production.
  - **To watch:** `sb_analysis_media_total{outcome="read_with_video"}` beside `waiting_for_video`. To go back: `false`; covers that wait are read alone at their next look, within an hour.
- **A video holds a speech server only while its sound is heard** (since 30 Dec). Before, it held the slot from before its download to after the paid answer, so with one server the videos went one after the other: about 270 an hour on 30 Dec, when $10 a day pays for about 580 ($0.72 per 1,000).
  - **`analysis.media.video.stt_ahead`** (0): so many videos more are fetched and made ready while the servers are busy, each in a worker of its own, so that the next sound is there at once. With 8 workers and two servers, 2 leaves 4 for pictures and for videos already heard. A video that has waited a third of `media.lease` for its turn goes back to the queue without losing a try.
  - **A second speech server:** `modelServers.cohere.replicas: 2`. It has its own volume (it downloads the model once more), and each server gets one video at a time. The first keeps running. Only the server that `speechServer` names is used more than once.
- **Videos and speech-to-text** (since 13 Nov): while every speech-to-text slot is busy (`stt_concurrency`, the number of speech servers, and `stt_ahead`), the workers claim images only, and videos are claimed again once a slot is free. Before, with videos first by deadline, the other workers kept claiming videos, waiting 5 s for the slot and putting them back, and images barely got through (about 23,000 files a day analysed on 12–13 Nov).
- **A video near its deadline** (`media.video.frames_only_within`, 6 h; since 13 Nov): while the slots are busy it is still claimed, and if no slot (or no whisper server) is free it is analysed from its frames alone, with `transcript_source` "none", rather than expire. `sb_analysis_transcriptions_total{outcome="frames_only"}` counts them; `sb-analysis stats` shows each platform's videos by captions, speech-to-text and frames only.
- **Throughput:** about 5 s an image per worker; a video without captions takes about its own length on a whisper server, and holds its worker all that time. So while TikTok has videos without captions waiting (always, in November 2026), the whisper servers' slots keep that many workers busy, and only the rest take images: on 13 Nov, 2 of 4, about 1,400 images an hour. Production runs 8 workers since 13 Nov (2 for speech-to-text, 6 for images, in 3,584 MiB and a 5 GiB `/tmp`, requesting 500m CPU: 4 workers used 0.23 cores; `TestProductionMediaLimitFitsWorkers` checks they fit). For more, raise `workers` with the memory limit (384 MiB each after 256 MiB) rather than add a replica: a second replica gets as many speech-to-text slots again, so two videos would share each whisper server and each would take twice as long. All workers share the process's 4 database connections, which they hold only for short reads and writes.
- **In `sb-analysis stats`:** the media line's "now" counts are of the files announced in the window (which may wait behind older files with nearer deadlines); "acknowledged in the window, whenever announced" counts the acknowledgements sent in it. A video's speech-to-text is logged as a request of its own (done, no tokens). It isn't counted as a re-send, nor, since 30 Dec, among the video route's requests when it cost nothing: until then it halved a video's tokens and cost there ($0.37 per 1,000 shown, $0.72 real). "Pending now by deadline" ends with the files waiting for their post or comment, counted as the worker decides it (a post or comment not stored yet, a comment in the sample, still within `owner_wait` and `owner_margin`), and the files whose owner isn't stored either but which go ahead without it: comments outside the sample (never stored), pages' and accounts' pictures, and files whose wait has ended. Before 14 Nov both were counted as waiting (on 13 Nov TikTok's 8,975 and Facebook's 5,205).
- **Where media comes from:** only files a collector downloaded and announced on `content.media.ready.v1` (or fbs's `fb.media.ready.v1`). The media metadata on `content.media.v1` (URLs, sizes) is not a hand-off and isn't read.
  - An announcement without a bucket or key can't be fetched and isn't queued. It counts in `sb_analysis_media_total{outcome="no_location"}`, with `ingest: media announcements without a file location skipped` in the log.
  - fbs's own media (`fb.media.ready.v1`) is analysed and acknowledged on `fb.media.processed.v1`, and its results go to `analysis.media.v1` when `analysis.media.facebook_results.publish` is on (the owner, 25 Dec, changing decision 17; off by default, the platform turns it on). Off, they stay in Postgres.
    - **Under the contract's IDs:** `fb:media:<uuid>` for the file, `fb:post:`, `fb:comment:` or `fb:account:` for its owner, `fb:account:<n>` for the account. In our database they keep fbs's (a bare UUID, `fb:page:<n>`).
    - **Left out, and counted:** a file one of those IDs can't be formed for (`no_file_id`, `no_owner_id`, `no_account`), the picture of an account that isn't followed (`not_followed`: a commenter's), and an erased account's own picture (`erased`). `sb_analysis_facebook_media_results_total{outcome}`; `media_analyses.fb_result` keeps it per file.
    - **Those stored before:** `facebook_results.publish_stored: true` sends each once, newest first, looking at `stored_batch` (500) a minute, without any AI call, with the version it has. Running it again sends nothing twice. `sb_analysis_facebook_media_results_waiting{kind}` shows how many are left while `publish` is on; at 0, `publish_stored` can go off.
    - **An erasure** publishes again, under the replacement, what was sent; what never went out stays in.
- **Transcripts:** a video of a contract post with captions uses the captions (the uploader's first, then the platform's speech-to-text; never a machine translation) and buys no speech-to-text. `transcript_source` says which: `platform_captions` or the speech-to-text model.
- **Images in a format not read yet** (since 13 Nov): JPEG, PNG, GIF and WebP are read. An image that none of them reads fails with its format named from its first bytes (`image: unknown format (heif-heic)`, `(avif)`, `(bmp)`, `(tiff)`, `(jxl)`; otherwise the content type, such as `(text/html; charset=utf-8)` or `(video ftyp isom)` for a video sent as an image). A known image format (HEIC/HEIF, AVIF, JPEG XL, BMP, TIFF) goes back for 6 hours without losing a try while its deadline is more than 18 hours away, so it can be analysed once a converter reads it, then fails for good as before; anything else fails at once. Watch `sb_analysis_media_total{outcome="unknown_format"}` and the log line `analysis: media in a format not read yet; kept for later` (with `platform`). On 13 Nov, 134 of 135 permanent failures in two hours were an unknown format; once named, they were all HEIC (`heif-heic`), all from TikTok, about 12 to 15 an hour. **HEIC and AVIF are converted** (since 13 Nov): the media image has libheif's `heif-convert` (`media.heif_convert`), which turns them into JPEG before analysis (log line `analysis: image converted to JPEG`, with `platform` and `format`). If the converter is missing or a file won't convert (`analysis: image not converted`), the image waits as above. The CI's image job sends a picture to HEIC and back inside the media image.
- **Memory and disk:** a video streams to a temporary file (`/tmp`, up to `analysis.media.max_bytes`, 500 MiB) and never passes through memory. An image is read into memory up to `image_max_bytes` (32 MiB) and `image_max_pixels` (40 megapixels, judged from its header before decoding); larger files fail permanently and are acknowledged. At start, `workers` is lowered to fit the container's memory limit (`worker_memory_mib` each, after 256 MiB), with a warning in the log. The chart gives `analysis-media` 2 GiB of memory and a 3 GiB `/tmp` (production: 3,584 MiB and 5 GiB, for 8 workers).

### QR codes (D-109)

`analysis.media.qr.enabled` (off by default) reads the QR codes in images and videos and publishes them in `MediaAnalysis.qr_codes` (contracts v1.14.0). An open library (gozxing) reads them in the media worker: no AI, no cost. What the model is asked doesn't change.

- **What is kept** (`media_analyses.result`, `qr_codes`):
  - a link and its domain; a WhatsApp or Viber link also gives the phone number;
  - a phone number in international form. One without a country code is read as Iraqi;
  - a payment code's shop name and number;
  - a Wi-Fi network's name;
  - any other text, up to 300 characters.
- **What is never kept:** a Wi-Fi password, a two-factor login secret, a user name and password in a link, the name on a contact card, and who gets the money in a payment code between two people. `content_withheld` says that something was left out.
- **No link is opened.** A short link stays short.
- **Size:** an image is read at its full size. A video's frames are taken a second time at `qr.frame_side` (1280); the model still gets them at `video.frame_side`. A code shown only between two frames is missed.
- **Not read:** profile pictures, thumbnails, files the budget or a policy skips, a file the model refuses, and a file whose identical copy was analysed before the switch was on. Turning it on doesn't read older files again: they are deleted.
- **Time:** about 20 ms for an image of 1080 × 1350 without a code, 0.14 s for 12 megapixels. The reader stops after 5 seconds, or at more than 300 corner marks: a picture filled with them would keep it busy for minutes.
- **Erasure (D-098):** erasing an account removes the codes from its own pictures, and the record is published again without them. Codes in other people's comments stay. Codes in files that arrive for it later aren't kept.
- **Watch:**
  - `sb_analysis_qr_files_total{outcome}`: found, none, gave_up, failed. The file's analysis goes on in every case.
  - `sb_analysis_qr_codes_total{kind}`: link, phone, payment, wifi, other.
- **Logs** never say what a code holds.

### What a logo stands for

`analysis.media.logo_types.enabled` (off by default) has the paid reading say for each logo it names what it stands for: brand, product, organization, media_outlet, person_public or other. So a company's logo can be told from a ministry's or a politician's emblem.

- **A logo linked to our registry takes the registry's type,** whatever the AI says.
- **Turning it on changes the prompt's version** for images and videos (`+logo` at its end), as with the two questions below.
- **Cost:** no more requests; about 340 characters more of instructions and a word for each logo, under $0.01 more per 1,000 images (an estimate).
- **A logo's mention** is then stored with its type. Today every logo counts as a brand, so a ministry that isn't in our registry yet is stored twice when the AI also reads its name: as an organisation and as a brand.
- **Published** once the contract has the field (`Logo.type`). Until then it is stored in `media_analyses.logos` only. Files read before have no type.

### A file is only perceived

`analysis.media.perceive_only` (off by default; the owner's D-234 of 2 Jan 2027: nothing is judged twice, and a post is judged once everything that belongs to it is there). The paid request for a picture or video then asks what is **in** it and not what it means. Its post's own reading judges, with what was perceived in all its files.

| Asked | No longer asked |
|---|---|
| the writing in it, up to 1,500 letters (500 before) | the file's mood, score and certainty |
| what it shows, in up to three sentences, with what carries a mood (mockery, mourning, celebration); for a video also the main points of what is said | its topics, and the list of all topics in the request |
| logos, labels, people, and names shown, written or spoken | advertising |
| `sexual_content`, `graphic_violence`, `weapons`, `child_safety`: what only whoever sees it can find | the other legal signs |

- **New in the request:** the name of the page (also for its own profile picture and banner; on a file in a comment, with the note that it isn't from the page), and the platform's own description of the picture (`alt_text`). Of that only what describes the picture goes along, without who published it, who is tagged, and handles; the AI is told that it is a machine's guess.
- **`analysis.media.name_moods`** (on by default): each name found keeps the mood toward it, since the portal's "Brands found" reads it. Off only once the posts' reading gives the names that only their pictures show, and the portal reads those.
- **In the store and on `analysis.media.v1`** (contracts v1.23.0) the file's `sentiment`, `topics` and `ad_type` are empty, and so is the version of the topic list. A name without a mood has none in the event and `none` in `entity_mentions`: nobody was asked, which isn't the same as neutral. A logo that is only seen is such a name.
- **Who reads a file's mood or topics here:** whether a file that came late has a post read again ([below](#posts-wait-for-their-pictures-and-videos)) goes by the names in it alone, [topics that rest](#topics-that-rest) doesn't count such a file as read, and the daily totals count a mention without a mood as a mention only.
- **Between this step and the posts' new reading,** a mood, a topic or an advertisement that only a picture shows is noted nowhere. So the two go out days apart, not weeks.
- **Each result keeps how it was asked** (`prompt_version` with `+see`, and `+moods` with the names' mood), and a batch's answer is read as it was asked for. So both settings can be switched with batches under way, and back.
- **Cost:** the topic list was most of the request. The platform expects $0.00015 in place of $0.00029 for a picture and $0.0002 in place of $0.00037 for a video, about $7 a day less (an estimate; `sb-analysis stats` shows what 1,000 files cost).

**Before it goes on: is anything seen less well?** Today's AI reads the same pictures twice as today and once in the new way:

```yaml
archiveReport.run: "see-1"
archiveReport.report: models
archiveReport.activeDeadlineSeconds: 7200
archiveReport.args: ["--run", "see-1", "--pictures", "300", "--models", "today+see"]
```

- **The last table decides.** The writing, logos and names that the first reading found should be found again in the new way at most 3 of 100 less often than when today's request is asked again.
- **"not asked"** stands where the new way has no answer: mood, topics, advertising and the legal signs that need no eyes.
- **It holds the pictures in memory,** so their files may go meanwhile. The run says what it will cost at most before it asks.

### Customer screenshots and news cards (D-109)

`analysis.media.screenshots.enabled` and `analysis.media.news_cards.enabled` (both off by default) add a question each to the image and video request. No request is added. The answers are published in `MediaAnalysis.screenshot` and `.news_card` (contracts v1.14.0) and stored in `media_analyses.result`.

- **Turning one on changes the prompt's version** for images and videos: `p5+shot`, `p5+card` or `p5+shot+card`, and the schema's in the same way. `model_changes` records it as a break in the series, because a longer request can move the other answers a little.
- **Cost:** 1,349 characters more of instructions and the answer format, about $0.04 to $0.13 more per 1,000 images with both on. It is an estimate; `sb_analysis_cost_usd_total` for `image` and `video` shows the real one.
- **What the service checks** before storing. A value that fails is dropped and counted, never corrected:
  - **a number** (speed, ping, amount) must also be in the text the model read in the image, and a speed needs a readable unit;
  - **a headline** must share at least half of its words with that text. Otherwise the whole card is dropped;
  - **a printed date** must be real, with its day and year in the text;
  - **a speaker** is kept only when the registry or the model says it is a public person;
  - **e-mail addresses, phone numbers and other long numbers** are masked in every text, whatever `analysis.privacy` says. **A name can't be recognised this way:** the instructions tell the AI to leave the customer's name out, and nothing checks it. Look at a sample before a client sees these fields.
- **A good speed test is included too.** The image's sentiment tells it from a complaint.
- **Not kept** for profile pictures, banners and thumbnails, nor for a file whose identical copy was analysed before the switch was on.
- **A card never says that the named page published it,** nor whether it is true. The comparison with that page's posts (`SourceCheck`) isn't built.
- **Watch:**
  - `sb_analysis_screenshots_total{kind}` and `sb_analysis_news_cards_total{kind}`: what was found;
  - `sb_analysis_output_repairs_total{kind=~"dropped_.*"}`: values that failed a check, by field. Many `dropped_speed` or `dropped_amount` mean the model guesses.

## Posts and comments with what the post shows

Most posts say the main thing in their picture or video, not in their text (the owner, 2 January 2027). Until then a post was read by its text alone, and a comment under its post's text. Built 2 January 2027, **off by default**:

| Setting | What changes |
|---|---|
| `analysis.media_context.comments: true` | A request about comments also says what the post's pictures and videos show, if at least `comments_speech` letters are said in one of its videos. |
| `analysis.media_context.comments_speech: 60` | How many letters that is. `0`: the comments under every post, also under a picture. |
| `analysis.media_context.posts: true` | A post is read together with what its pictures and videos show: mood, topics, names and signals are those of the whole post. |
| `analysis.media_context.max_chars: 900` | So many letters of it go along for one post. |

- **What goes along** is what the AI read in each file before: the description, the writing in it and what is said, in the post's order. When it doesn't fit, the speech is cut first, then the writing; descriptions take at most half. A video's cover counts only while the video itself isn't read. The platform's own captions stand in where no speech was written down.
- **Only what was read before.** A post or comment that comes before its picture was read is read as until now, unless posts wait (below).
- **Comments, only under a video with speech** (since 2 January 2027): on 120 texts marked for `context-1` the readings with the media were no better in general (58 to 56), but better where the video has speech (28 to 12; comments 14 to 6). That group was picked afterwards, so [a fresh sample](#the-sample-under-videos-with-speech) decides first. What counts is the longest speech of one video as far as it goes along, or the platform's captions. Under a shorter one, a picture or a post without files the request is letter for letter the one sent without the setting, and so is every request about posts. By the platform's count of 2 January that is 50,800 of 212,200 comments a day under videos with speech, some of them too short, and about $0.28 a day more. With `grouping.pack_items` above 0, a request that holds one such post carries the longer instructions for all of its posts.
- **Privacy:** the same rules as for the post's text (`privacy.mask_pii`, `privacy.mask_tagged_users`); a person tagged in the text is hidden in the picture's text, too.
- **Names of the text come first.** The names of our list that code finds in a post's text go along in one list (`hints`), those found only in what is shown in another (`shows_hints`), and the instructions say: first every name of the text, as if there were no picture, then those only shown that the post is about. Until 2 January 2027 they were one list, and names from the pictures took the place of names from the text: of 100 names that stand clearly in a post's text, 42 and 45 were given without the pictures and 32 with them.
- **Where a name stands:** each name of a post's reading has an origin. `text`: the post's own text holds it. `image` or `video`: only a picture or video shows, writes or says it, and the first that does counts. A name that nothing holds word for word stays `text`, unless the post has no word of its own. The same name is in that picture's own reading, too: whoever adds up mentions counts the post once.
- **In the readings:** the stored version ends in `+media` (both), `+cmedia` (comments only) or `+pmedia` (posts only). With `comments_speech` above 0 a comment carries the ending of its own request: those under other posts, and all posts, keep theirs. To go back: `false`. The first requests after a change write the prompt's cache once more (a few cents).

**Compare first** (paid; about $0.50 for these numbers). The Job reads the same texts three times with today's model: twice as today, once with what the posts show.

```yaml
archiveReport.enabled: "true"
archiveReport.run: "context-1"
archiveReport.report: models
archiveReport.activeDeadlineSeconds: 7200
archiveReport.args: ["--run", "context-1", "--models", "today+media", "--with-media", "--comments", "600", "--posts", "300", "--per-post", "5"]
```

- **`--with-media`** draws only texts of posts with a picture or video that was read, half of them of posts with little text of their own (under 60 letters without links, hashtags, signs and emoji), as evenly as the platforms have them.
- **The last two tables** of the report say what changes: `12 → 31` means that 12 of 100 readings change when the same request is sent once more, and 31 with what the post shows. Only what is above the first number comes from the picture or video.
- **Where the names stand** (a third table): of the names of our list that stand clearly in the text, how many each of the three readings gives, with the change and its margin; where the names stand that a reading loses or gains (in the text, only in what is shown or said, in neither); and how many readings hold 12 names, the most that are kept. It is counted from the readings that are there: start the same Job again with this version, and a finished run asks nothing (`expected cost: at most about $0.00`) and prints its report.
- **The same again after a change of the request:** `today+media2` (up to `+media9`) is the same way under another name. A run that has `today+media` keeps those readings, its page and its score, and asks anew for the other. The report shows both. On `context-1`, with the names kept apart:

```yaml
archiveReport.args: ["--run", "context-1", "--models", "today+media2", "--with-media", "--comments", "600", "--posts", "300", "--per-post", "5"]
```

- **Asked about each name (`today+media3`):** with what the pictures show, a post's reading leaves out about 10 of 100 clear names of its text, and wording alone didn't cure it. This way asks today's model about each clear name of our list in a post's text on a line of its own: whether the post is about it, and the mood toward it only then. What it says yes to counts as an entity; comments are asked as with `today+media2`. On trial only: no setting switches it on. The third table then has three lines more: how many clear names weren't given because the answer says the post isn't about them, and how many have no answer; and of the names that both readings without the pictures give, how many of 100 got a no and how many nothing. **The bar, set before the run:** of 100 of these names at most 5 get a no and at most 2 no answer. Look at `names the first hasn't`, `in the text itself`, too: asked about each, the model may say yes to more names than it gives by itself today. About $0.20 on `context-1`:

```yaml
archiveReport.args: ["--run", "context-1", "--models", "today+media3", "--with-media", "--comments", "600", "--posts", "300", "--per-post", "5"]
```

  **Its run (2 January 2027): comments pass, posts don't.** Of 100 clear names a post's reading leaves out 7.9 ± 4.7 more with the pictures, 23.5 of 100 get no answer at all. It was the third way of asking one reading for both, so there is no fourth.
- **The post as a whole, asked apart (`today+about`, `today+seen`):** the names stay those of the reading of the text, which waits for no picture. What the whole post is about (mood, topics, intent, emotion, signals) comes from a second answer that is asked for nothing else, and takes the place of the first one's. There are two ways to get it, both on trial only, and no setting switches them on:
  - `today+about`: a second, short request with the text and what the files show. For every post with a file that was read: pictures, videos (with what is said in them), several files.
  - `today+seen`: the picture is read as in production, and the same answer also says what the whole post is about. Only for posts with one file, a picture; for the others `today+about` stays the way.

  `today+about` by itself needs no file and runs on `context-1` (a few cents):

```yaml
archiveReport.args: ["--run", "context-1", "--models", "today+about", "--with-media", "--comments", "600", "--posts", "300", "--per-post", "5"]
```

  `today+seen` needs the pictures, and the collectors delete a file once it is read. So it has **a run of its own, `seen-1`, with new posts**: posts with a text whose only file is a picture that still waits for its turn, the platforms taking turns. These are posts of Facebook, Instagram and YouTube: a TikTok post brings a cover beside its video or photos. The Job holds the pictures in its memory and makes no copies, so there is nothing to clear afterwards; production reads the same pictures meanwhile, as always. Each picture is read twice as in production (`today+picture`, which this run adds by itself) and once with the questions about the whole post; each text twice as today and once as `today+about`, which is told what this run's first reading saw in the picture. About $0.40 for 200 posts. By day, not during the nightly copy:

```yaml
archiveReport.enabled: "true"
archiveReport.run: "seen-1"
archiveReport.report: models
archiveReport.activeDeadlineSeconds: 7200
archiveReport.args: ["--run", "seen-1", "--models", "today+about,today+seen", "--posts", "200"]
```

  The report puts today's first names on both sides, so a change is one of the answers about the whole post. Its last table sets the pictures' own fields side by side: read once more, and read with the whole post asked about. **The bars, set before the run:** `what a client sees first` changes at least 15 of 100 more than by repetition; the mood is the opposite of that toward all the post's names in at most 3 of 100 posts more; and for `today+seen` the picture's words, mood and topics are found again at most 3 of 100 less often than when it is simply read once more. If both pass, `today+seen` for posts with one picture, since it is cheaper, and `today+about` for the rest. Whether the changed answers are better, a person says on the page below, made with the way that passes.

  **Both have run (2 January 2027, $0.55 together).** `today+seen` is out: with the whole post asked about, the picture's own words are found 3.4 of 100 less often and its logos 11, and a post gets 2.4 topics instead of 1.6. `today+about` changes what a client sees first in 15 of 100 posts more than repetition does on `context-1` (32 → 47), and in 8 more on `seen-1` (26 → 34), so not enough for every post. A mood against all the names of the post's text comes no more often than before. Where it helps, the table below says.
- **For which posts a second answer is worth it:** several runs put together, from the readings that are there. Free, and it prints counts only:

```bash
sb-analysis models report --run context-1,seen-1
```

  It shows `today+about` by how much a post says itself (under 60 letters of its own, 60 to 200, more) and by what its files show (pictures, a video with speech, a video without, only a video's cover), then both together. `32 → 47` and `+15 ± 7`: 32 of 100 posts change when today's reading is simply repeated, 47 with the second answer, and the 15 more are between 8 and 22. The new answer is measured by both of today's readings, not only by the first, so its figure differs a little from the run's own report; the names are the same on both sides. A post that two runs drew counts once. The report of a single run ends with the same table. **What a group must show, set before the table was printed:** at least 15 more, and still more than 5 with the margin taken off. Two groups were named beforehand: posts with little text, and videos with speech (`little text, or a video with speech` is both together). Another row that stands out is a hint only: among twenty rows one looks good by luck.

  **Posts without a second answer** keep the text's, as today: those without a file, and those whose file isn't read (no money left for it, lost, or not collected yet).
- **When the posts may go on:** the change of the clear names is within its margin, and names that only the picture shows still come in. The line `followed by a client` shows the same for the names that matter most: how many there are, and how many of 100 each reading gives.
- **Change isn't quality.** A person says which reading is right, on a page of the texts where today's model said the same twice and something else with the picture. It shows the post, its picture's description, the writing, the speech and a link, and doesn't say which reading is whose:

```bash
sb-analysis models sheet --run context-1 --models "today+media" --texts 120 > context.html
```

```bash
sb-analysis models score --run context-1 --models "today+media" --texts 120 "m1a2b3c 1A 2= 3B 4x"
```

- **A page from several runs:** `--run context-1,seen-1` takes a text of each in turn. The second run's numbers begin above 1,000, so each stands on the page once. `today+about` was asked about posts only, so these pages have no comments. `--only little,speech` keeps to posts with one of these (`little`, `some`, `much`, `speech`, `silent`, `picture`, `cover`). The score needs the same runs, models, `--texts` and `--only` as the page:

```bash
sb-analysis models sheet --run context-1,seen-1 --models "today+about" --texts 60 > posts.html
```

- **The score counts posts and comments apart,** each also by whether the post has little or more text of its own and by what its files show, for `media_context.posts` and `.comments` are two switches. `decided` says whether a group is enough by itself: of 20 texts where one reading was better it takes 15, of 30 it takes 21.

- **The page holds what people wrote.** Keep it on that computer, out of chats and git, never print it in a Job, and delete it when the marks are sent.
- **Other models** can be told the same: `MODEL@none+media`. And [a person's marks](#a-persons-marks) can judge it: `--run measure-1 --models "today+media"` reads the marked comments that way, and `marks report` sets it beside the person.

### The sample under videos with speech

Whether `media_context.comments` goes on is decided by two pages (the rule was set on 2 January 2027, before the sample was drawn):

1. **Two runs, of new posts only.** `--with-speech 60` draws only texts of posts in whose video at least 60 letters are said, each platform in the share it really has, and none of a post that any run had before. About $0.50 for both, by what `context-1` cost. Comments, then posts:

```yaml
archiveReport.enabled: "true"
archiveReport.run: "speech-1"
archiveReport.report: models
archiveReport.activeDeadlineSeconds: 7200
archiveReport.args: ["--run", "speech-1", "--models", "today+media", "--with-speech", "60", "--comments", "400", "--posts", "0", "--per-post", "3"]
```

```yaml
archiveReport.enabled: "true"
archiveReport.run: "speech-2"
archiveReport.report: models
archiveReport.activeDeadlineSeconds: 7200
archiveReport.args: ["--run", "speech-2", "--models", "today+about", "--with-speech", "60", "--comments", "0", "--posts", "400"]
```

2. **A page for each.** `--hide-shown` leaves out what our AI found in the video. One of the two readings was made from it, so a judge who reads it there only finds its own source again. 90 texts, so that 60 are left:

```bash
sb-analysis models sheet --run speech-1 --models "today+media" --texts 90 --only speech --hide-shown > speech-comments.html
```

```bash
sb-analysis models sheet --run speech-2 --models "today+about" --texts 90 --only speech --hide-shown > speech-posts.html
```

3. **The judge opens every post and plays its video.** Where it doesn't play, the text stays without a mark and the next one comes. The judge ends after 60 texts where A or B was better; `=` and `x` don't count. If the page ends before, draw one more run and put both on one page (`--run speech-1,speech-3`).
4. **The bar: 39 of these 60** for the reading with the media, each page by itself. If both readings were equally good, luck alone would bring that in about 1 or 2 of 100 samples; if the true figure is 7 of 10, it is found in 84 of 100.

```bash
sb-analysis models score --run speech-1 --models "today+media" --texts 90 --only speech "m1a2b3c 1A 2= 3B"
```

The pages hold what people wrote. Keep them on that computer, and delete them when the marks are in. Giving one to a company's AI is the owner's decision each time.

5. **If the comments pass:** `media_context.comments: "true"`, nothing else. Watch `sb_analysis_read_with_media_total{kind="comment"}`: about a quarter `with`. The posts' second answer isn't built, and waits for its own page.

### Posts wait for their pictures and videos

Most posts are read before their files: 92 of 100 on TikTok, whose videos are read 1.4 hours later in the middle (the platform's count, 2 January 2027). The owner's D-234: a post is read once, when everything of it is there. With `media_context.posts` on, these settings (migrations 00092 and 00099, **all off by default**) do that:

| Setting | What changes |
|---|---|
| `media_context.wait: 36h` | A new post waits until it is whole, at most this long, then it is read with what is there. At most 48h. |
| `media_context.client_wait: 60m` | The same for the posts that concern a client. `0s`: they are read at once. Needs `media.pages_first`. |
| `media_context.first_wait: 30m` | One that names no file waits only this long for a first one to be announced. Once one is, it waits as the others do. |
| `media_context.names_files: [facebook, instagram, tiktok, youtube]` | Platforms whose posts name all their files. There, a post that names none has none, and doesn't wait. |
| `media_context.without_text: true` | A post without a word of its own, which is never read otherwise, is read once it is whole and one of its files was read; at the limit with what was read by then. If nothing was, it is read with the first file that comes within `again_within`: that is its first reading. |
| `media_context.again_daily: 0` | A post read without its files is read once more when they come, at most so many a day. 0: never, as D-234 wants it. |
| `media_context.again_within: 72h` | How long after the reading that is possible, and how long a post without a word is kept for its files. |

- **A post is whole** when each file it names, or that was announced for it, has an end: it was read, given up, skipped or deleted, or its collector said that it will never be stored. The pictures of a post that it shares count too, where the collector names them.
  - **A file that will never be stored** (contracts v1.24.0, `content.media.deleted.v1` with `NEVER_STORED`) is kept in `analysis.media_never` for a week, as this can be said before the post comes. If the file comes all the same, the post waits for its reading.
  - **Instagram's list** shows fewer files than a post can have. Such a post (`coverage.reason: list_only`, and fewer files than `ig.media_count`, or no number) waits for its own page, which comes about a day later.
  - **A YouTube video** waits for its description, `batch.title_wait` long.
- **The posts that concern a client** are those of hot and clients' accounts, of the set read in full, those read in real time, and those whose text names a client's brand: a tracked entity, a keyword tied to one (while `comments.always_brand` is on), or a followed name that isn't held back (`tracked_names`, also with `apply` off). Alerts look at a post's reading.
- **Their files go first:** before all others, in real time and not in a batch. Every other post's files go first once it has waited a third of `wait` (12 of 36 hours); those may still go in a batch. Both need `media.pages_first`. The money of the day holds as before.
- **Old posts don't wait** (`history.after`): most of their files aren't read.
- **An edit** neither ends the wait nor begins it again, unless the post names a client's brand now: then the shorter limit counts, from when it first came.
- **Read once more** (only with `again_daily`) where it can matter: the post has under 60 letters of its own, or its files bring a name, a topic or a mood its reading lacks. Once a post, at the priority of the comment sample. Of more than the day's number, those with little text go first, then those read last. The reading before it stays.
- **Comments don't wait for it.**
- **Each reading says how many of the post's files it saw** (`analyses.media_seen`; empty: the settings give none).
- **To watch:**
  - `sb_analysis_post_media_waits_total{platform, outcome}`. Of whole posts: `ready`, `unread` (none of their files could be read) and `none` (they have none). Of those read at the limit:
    - `missing`: a file the post names never came, and nobody said that it won't. Many on one platform: its collector doesn't send `NEVER_STORED`, or its files don't arrive.
    - `rest`: Instagram's own page of the post never came.
    - `unfinished`: the files came, and we hadn't read them yet. Many: the money or the workers don't reach.
    - `none`: no file was ever announced.
    - Of posts read before: `read_again`, `first_read`, `same` (the files add nothing), `too_late` and `no_files`.
  - `sb_analysis_posts_waiting_for_media{kind}`: waiting now.
  - `sb_analysis_read_with_media_total{platform, kind, media}`: readings with and without what the post shows.
  - The log line `analysis: posts whose pictures and videos were read after them` gives each round's counts, posts without text among them.
- **What it costs the database:** once a minute, all waiting posts are looked at. With 50,000 posts and 400,000 files that took 1 to 3 seconds in a test, beside other work.
- **To go back:** `wait: 0s`. Posts already waiting go at their time or when they are whole. Files marked to go first stay so.

**Old posts' files** (`analysis.media.history_share`, 0.5 by default, as before): the share of the picture and the video money up to which the files of posts older than `history.after` are read. With `0` they take none, at any hour, so it is all there for new posts. They wait until their collector deletes them; their faces were looked for. Texts keep `history.budget_share`.

## Speech-to-text

Videos are transcribed by a speech-to-text server inside the cluster: **Speaches** with Whisper large-v3-turbo, CPU only. The chart's `whisper` component runs it, and production turns it on (the owner, 7 November 2026). The audio never leaves the cluster.

- **Captions first:** a video whose post has the platform's captions uses them, and isn't sent to Whisper.
- **More servers** (`whisper.replicas`; a second one is the owner's choice of 11 Nov, D-052):
  - Each server has its own Deployment, 10Gi volume (it downloads the 1.6 GB model once, from huggingface.co) and Service. The first keeps the names it had alone, so adding servers leaves it running.
  - The chart gives the analysis every server's address (`analysis.providers.whisper.base_urls`), and sets `stt_concurrency` to the number of servers.
  - Each server gets one video at a time: a transcription waits for a free one. A shared Service balances connections, not requests, and connections are reused, so two videos could otherwise land on one server.
  - Each server requests 2 CPU and 4Gi (limits 3 CPU and 6Gi). Throughput grows with the servers: about 1,000–2,000 TikTok videos a day each, at roughly real time.
  - **A server that can't be reached** (down, or a new replica not ready yet) leaves the pool, with `analysis: speech-to-text server unreachable` in the log. It is tried every 10 s and rejoins as soon as it accepts connections (`... answers again, back in the pool`).
    - A video waits up to 1 minute for a reachable server. If none comes, it goes back to the queue for `stt_retry_after` without losing a try, as when Whisper is busy. This also covers a single server during a restart.
    - It counts in `sb_analysis_transcriptions_total{outcome="unavailable"}` and `sb_analysis_stt_deferred_total`.
    - Before 11 Nov (pull request #37 alone), a video sent to a server that wasn't Ready yet failed at once and lost a try.
  - **An error from a server of the pool names it** (`server sba-whisper-1: provider: status 500 ...`). An HTTP error is Speaches' own, so the server's log says why.
- **The model on each server's volume is checked at every start** (the init container, `files/whisper-model.py`). Each file must be present, of the Hub's size and with the Hub's checksum (SHA-256 for `model.bin`, the git blob hash for the others); without the Hub, present and not empty.
  - A faulty copy is set aside in `/data/huggingface/faulty-models/` (once; a later one is removed), and the revision is downloaded again.
  - From 7 to 11 Nov the first server's copy couldn't be loaded ("Cannot load the target vocabulary from the model directory"): every transcription it got answered 500. The old check skipped `vocabulary.*`.
- **A server counts as started only once it transcribes:** its startup probe (`files/whisper-ready.py`) sends a second of silence to `/v1/audio/transcriptions`, which loads the model. Until that succeeds, the pod isn't Ready, its Service has no endpoint, and the analysis passes over it. `/health` alone answers even when the model can't load. The probe runs every 20 s, for up to 15 minutes, then the container restarts.
- **Speech-to-text failing on a video's last try:** if the server still answers with an error (HTTP 5xx) on the video's last allowed try (`analysis.media.max_tries`), its frames are analysed without a transcript instead of the whole video failing (the master, 11 Nov). Its `transcript_source` reads `none`. Earlier tries fail and are tried again as usual.
- **A transcript that repeats itself is cut** (since 22 Dec; on by default, `analysis.media.video.stt_max_repeats: 4`), whichever speech model wrote it. A model that loses the thread writes one phrase, or one letter, over and over.
  - A phrase of up to 30 words that comes more than 4 times in a row is kept 4 times, and "…" marks the cut. A letter (or up to 4 letters) written more than 10 times in a row inside a word is kept 3 times.
  - It happens before the text is stored, published or sent to the AI. The stored result says how many characters went (`transcript_cut`); the published transcript has the "…".
  - Captions from the platform aren't touched. `0` turns it off.
  - `sb_analysis_transcripts_cut_total{model}` counts them. A share that rises after a change of speech model speaks against the new one.
- **Kurdish videos** (since 22 Dec). No speech model here knows Kurdish: told that a Sorani video is Arabic, it writes Arabic-looking text that nobody said. A video without captions is taken as probably Kurdish when
  - its post's text is Sorani or Kurmanji by the language rules (`internal/dialect`), or
  - its post has fewer than 15 letters, and more than half of the account's 20 latest analysed posts (at least 5, of the last 90 days) are Kurdish.
  - **Always counted:** `sb_analysis_kurdish_videos_total{by,outcome}`, with `by` "post" or "account".
  - **`analysis.media.video.skip_kurdish: true`** leaves the transcript empty: no speech-to-text is used, the frames and the post's text are analysed, and `transcript_source` reads `none`. It is off by default; then the video is transcribed as before (`outcome="transcribed"`).
  - **Not covered:** Kurdish speech under an Arabic post. And with the switch on, Arabic speech under a Kurdish post gets no transcript.
- **Trying failed videos again:** `sb-analysis media-retry --reason transcribe [--platform tiktok] [--since 120h] [--min-left 6h]` counts the media files that failed with that text in their error, and how many still have `--min-left` before their deadline. Add `--apply` to put those back from their first try. It prints counts only.
- **A media job cut by a shutdown** (a deploy or restart) goes back to the queue at once without losing a try (since 11 Nov; before, it counted as a failure). An answer that has already come is stored, with its cost, within 20 seconds (since 25 Dec; before, it was lost with an ERROR `media result not stored`, and the file was read and paid for again once its lease ended, after `media.lease`).
- **Limits:**
  - one transcription at a time per media process and server (`analysis.media.video.stt_concurrency`, raised by the chart to the number of servers);
  - the first 10 minutes of a video at most (`max_seconds`).
  - A video that finds the slot taken waits `stt_wait` (5s), then goes back to the queue for `stt_retry_after` (2m) without counting a try: images keep flowing, and the file's deadline still applies.
- **Slow by nature:** on shared CPUs, Whisper runs at about real time or slower.
  - In production a call may take 20 minutes (`analysis.providers.whisper.timeout`), and a media job's lease is 45 minutes.
  - A failed call isn't retried at once; the media queue retries the video with its backoff.
- **Pinned:** the image by digest and the model by revision (`whisper.image.digest`, `whisper.model.revision`).
  - The init container downloads that revision once onto the pod's 10 GiB volume, and later starts find it there.
  - It downloads by plain HTTP, streamed to the volume (`HF_HUB_DISABLE_XET=1`), with a 3 GiB memory limit. The Xet client buffered the 1.6 GB model in memory and was OOM-killed at 1 GiB in production (7 Nov).
  - The server runs offline (`HF_HUB_OFFLINE=1`), so it never fetches anything else.
  - To change the model, change the revision: the init container downloads it, points the cache at it and removes the old one.
- **Rollout:** `Recreate`, because the volume can be mounted by one pod at a time.
- **To look:**
  - `sb_analysis_media_pending{type="video"}`: the videos waiting;
  - `sb_analysis_transcriptions_total{outcome}`: calls that worked or failed;
  - `sb_analysis_stt_deferred_total`: videos put back while the slot was busy;
  - `sb_analysis_transcripts_cut_total{model}`: transcripts in which the model repeated itself;
  - `sb_analysis_kurdish_videos_total{by,outcome}`: videos whose speech is probably Kurdish.
- **Alerts:**
  - `AnalysisVideoBacklogGrowing`: the video backlog has grown for an hour;
  - `AnalysisTranscriptionsFailing`: at least 3 speech-to-text calls failed in 30 minutes, more than 10% of them (since 13 Nov; any single error fired it before, often of a video that then succeeded).
- **If it can't keep up:** the options are a smaller Whisper model, CPU-optimized nodes, or a speech-to-text API. Each is a cost choice for the owner.
- **If it fails:**
  - look at the `…-whisper` pod: the init container's log shows the model download, the server's log the calls;
  - check the volume (`kubectl get pvc`);
  - check that `analysis.providers.whisper.base_url` (set by the chart) reaches the Service.

## A second model on the same images (D-108)

A test, **off by default**: a model on our own server reads up to 1,000 images after Haiku has, and a report compares the two. What it does and doesn't do: "Our own models" in [the evaluation notes](../analysis/evaluation.md).

1. **Start the model's server** (next section). On the shared server this is heavy work: it needs the owner's yes, a limit on its processors, and a quiet hour.
2. **Turn it on** in the values. The provider's `timeout` must be at least as long as the comparison's.

```yaml
config:
  analysis:
    providers:
      own-images:
        kind: openai_compat
        base_url: http://<release>-model-<name>:8000/v1
        timeout: 10m
        max_retries: 0
    media:
      compare: {enabled: true, provider: own-images, model: <owner>/<name>, share: 0.05, max_images: 1000, timeout: 10m}
```

3. **Follow it:** `sb_analysis_media_comparisons_total{outcome}`. `ok` is an answer; `invalid`, `cut_short`, `refused` and `timeout` are the model's failures, and are kept as such; `busy` images were left out; `full` means the test is over. Many `error`: the server can't be reached.
4. **Read the result:**

```bash
sb-analysis media-compare report
```

5. **Turn it off** when it says `full`, and stop the server.

- **`share`:** the model takes one image at a time, so a larger share only means more `busy`. A model that needs a minute an image reads 1,000 in about 17 hours.
- **An erasure** that removes a picture's analysis removes its comparison too.
- **A new prompt version** during the test starts a second report, since the two models must have had the same question.

## Other models beside today's

How well would open models read our texts, and what would they cost? `sb-analysis models` has several of them read the same texts as today's model, which reads twice to show the noise (the owner's yes of 29 December 2026, for models at DeepInfra). It is a test: nothing it reads is published, counted or used.

```yaml
archiveReport.enabled: "true"
archiveReport.run: "models-1"
archiveReport.report: models
archiveReport.activeDeadlineSeconds: 10800
archiveReport.args: ["--run", "try", "--comments", "12", "--posts", "8", "--models", "google/gemma-4-26B-A4B-it@none,openai/gpt-oss-20b@low"]
```

- **`--run` names the test.** The same name goes on with the same texts: what is answered isn't asked or paid again, a model added later reads the same texts, and a run that broke off goes on (with a new `archiveReport.run`, as always). A new name draws new texts.
- **A model that hangs** holds nobody up: 10 minutes for one answer, and after 5 failed requests or 75 minutes it is left out for now, with a line in the log. The next Job of the same `--run` asks it for what is missing.
- **`--models`:** each as `MODEL[@EFFORT][+single][+media][:TEXTS]`, with commas between them. `+media` tells it what the post's pictures and videos show ([more](#posts-and-comments-with-what-the-post-shows)). The effort goes along as `reasoning_effort`: `none` turns thinking off at DeepInfra where the model allows it, `low` is the least gpt-oss has. `nothink` says it in the chat template instead (`enable_thinking: false`). `+single` (texts only) asks for each label on its own instead of a list of what applies: true or false for spam, sarcasm, hate, threat, harassment and urgent, and the kind of advertising or none. Two sentences are added: to look for a second topic, and not to list a name only because a hint does. An answer is then limited to 2,000 tokens and 600 for each text. `:300` lets a dear model read only so many texts. Each model needs a price in `analysis.pricing`.
- **`--comments`, `--posts`, `--days`:** how many texts a new run draws, the same number from each platform, among those the AI read and that were published in the last days.
- **The money:** `--max-usd` (15) is for **all runs together** and stops the test by itself. It isn't part of the day's budget. What a request cost is DeepInfra's own figure.
- **A model that can't keep to the schema:** when none of its first three requests gives an answer in it, they stay in the report as its result, and it is asked again as `MODEL (free)`: any JSON, with the schema in the instructions.
- **Pictures** instead of texts, in a run of their own: `--run pictures --pictures 300`, with models that take pictures.
  - It draws pictures of posts and comments announced in the last days, read already or still waiting, the same number from each platform. Videos and accounts' own pictures are left out, and so is a picture whose file is gone by now: the log counts them.
  - Today's model reads them twice here as well. The live worker, its queue and the acknowledgements aren't touched.
- **Where it is kept:** `analysis.model_trial_texts`, `model_trial_pictures`, `model_trial_requests`, `model_trial_readings` and `model_trial_picture_readings`, without the texts and pictures themselves. An erased post or picture leaves them too. The tables can be emptied once the choice is made, except the comments of [a person's marks](#a-persons-marks): the marks go with them.

**Reading the report** (at the end of the Job's log; again with `sb-analysis models report --run try`). Counts only.

- **First table:** what each model answered. `no answer` is the network or the server, asked again when the run goes on. `cut short`: the answer reached the limit of 16,000 tokens, mostly because the model repeated itself; its tokens stand in the second table. `rejected`: the server doesn't take such a request; the reason stands below.
- **Second table:** tokens, time and cost. **`of it thinking` should be 0:** if not, the model thinks although it was told not to, which costs time and money.
- **Third table:** how often a model says the same as today's model. Compare each column with `[2]`, today's model asked again. `all a client sees first` counts mood, topics and known names together.
- **"Mixed"** is the mood that models use most differently. `mood, where neither says mixed` leaves those texts out, and the table `each mood` shows who says which: `negative 400: 360, +25` means that today's model said it 400 times, the other one 360 of these times too, and 25 times where today's didn't.
- **`topics and names, all texts together`** shows whether a model gives fewer or others: `topics 1,500: 900, +400` means that today's model gave 1,500 topics, the other one 900 of these too and 400 that today's didn't, so 1,300 in all.
- **For pictures** the last tables count what today's model found: `words of the writing 5,120: 81.0%, +640` means that today's model read 5,120 words, the other one read 81 % of them too, and 640 words that today's didn't.
- **Agreement isn't quality.** Where a model differs, it may be the one that is right. That takes a person:

```bash
sb-analysis models sheet --run full --models "google/gemma-4-26B-A4B-it@none,Qwen/Qwen4-35B-A3B@none" --texts 200 > models-sheet.html
```

- **The page** shows 200 texts that today's model and one of the two read differently, without saying which reading is whose. Somebody who knows Iraqi marks the better one and sends the line at the bottom.
- **It holds what people wrote.** Keep it on that computer, out of chats and git, never print it in a Job, and delete it when the marks are sent.
- **The marks,** with the same run, models and number of texts:

```bash
sb-analysis models score --run full --models "google/gemma-4-26B-A4B-it@none,Qwen/Qwen4-35B-A3B@none" --texts 200 "m1a2b3c 1A 2= 3B 4x"
```

### What a smaller picture costs

Instagram can give a post's picture at once, 640 pixels wide, in place of the larger one a day later. Is it good enough to read? Today's model reads pictures twice as it gets them now, then up to 100 of them once more at most 640 wide.

```yaml
archiveReport.run: "pictures-2"
archiveReport.report: models
archiveReport.activeDeadlineSeconds: 7200
archiveReport.args: ["--run", "pictures-2", "--pictures", "250", "--platforms", "instagram", "--models", "today+640:100"]
```

- **Which 100:** those in which the run's own first reading found at least 20 letters, and that are wider otherwise. So the smaller ones are read after all others were read once. A usual picture of 1080 x 1350 is sent 640 x 800 in place of 819 x 1024; a story of 1080 x 1920 is sent 576 wide anyway and isn't among them.
- **The log says how many that were:** `today+640: 180 of the 250 pictures are wider otherwise, and in 120 of these today's model found writing the first time; it was asked about 100`. Until 2 January 2027 they were drawn from pictures read before the run, whose files are gone by then, so `pictures-1` had none. A model that had nothing to read has a line that says so.
- **The table to look at is the last one:** how much of what today's model found the first time it finds when asked again, and how much in the smaller picture. Only what the second column has less than the first is lost by the size.
- **We make the picture smaller ourselves,** so Instagram's own small file can be a little worse.
- **It costs** about 32 cents (up to 600 readings of about $0.00054) and holds the pictures in memory, so their files may go meanwhile. `--platforms` matters to a new run only.

### Text in pictures: a small reader of our own

Could small open models on our own processors read the writing in pictures (the master, 1 January 2027)? [PP-OCRv5](https://huggingface.co/PaddlePaddle/arabic_PP-OCRv5_mobile_rec_onnx) by PaddlePaddle (Apache 2.0) finds the lines with one model and reads them with two, one for Arabic and one for Latin letters and digits: 21 MB together. Off by default, nothing live uses it, it costs nothing and no picture leaves the pod for it.

**1. Build the image** `analysis-ocr-trial` of `deploy/docker/Dockerfile` (the models are in it, each pinned by its SHA-256).

**2. Run it together with the paid models,** in one Job. The [small comment model](#a-small-model-of-our-own)'s Job runs it, with this image in its place. It needs migration 00090.

```yaml
classifyTrial.enabled: "true"
classifyTrial.run: "pictures-1"
classifyTrial.image.repository: <the platform's registry>/sb-analysis-ocr-trial
classifyTrial.activeDeadlineSeconds: "10800"
classifyTrial.resources.requests.memory: 2Gi
classifyTrial.resources.limits.memory: 3Gi
classifyTrial.args: ["--run", "pictures-1", "--pictures", "300", "--models", "Qwen/Qwen3.5-9B@none,google/gemma-4-26B-A4B-it@none,google/gemma-3-12b-it"]
```

- **Not later in a run of its own:** a collector deletes a picture's file soon after the paid reading. The same `--run` can be started again, but by then most files are gone.
- **What it takes:** the reader 0.4 GB of memory and, for 300 pictures, about 10 minutes of one processor in all; the command holds the pictures in memory, well under 1 GB.
- **The paid models cost** what they cost without it. It gets each picture with its longer side up to 2,400 pixels; the paid models get `analysis.media.image_max_side`.
- **The run keeps small copies** of its first 80 pictures in the database for the page below: whole pictures without cut-outs, about as large as a square of 800 pixels, 5 to 10 MB in all. They go again in step 5.

**3. The report** (the Job's log, or `sb-analysis models report --run pictures-1`) has two tables more: every reader beside every other, and how much each has of the words that two *other* models both read. That is the nearest thing to the truth without a person. It stands under `writing:pp-ocrv5`, and isn't in the tables on moods and topics, since it gives neither.

**4. A person says what is right,** in one sitting of at most 30 minutes, on a computer or a phone, for somebody who reads Arabic:

```bash
ssh root@SERVER "k3s kubectl -n analysis exec deploy/<release>-analysis -- sb-analysis models sheet --run pictures-1 --pictures 50" > writing.html
```

- It shows the pictures with the texts that were read in them, without saying whose they are. Each text gets one of four grades. The same text from two readers is there once.
- **It stops at 30 minutes' worth,** so with five readers it shows fewer than 50 pictures. `--models "writing:pp-ocrv5,Qwen/Qwen3.5-9B@none"` leaves the other readers out and has room for more pictures; today's model is always there.
- **It shows people.** Keep it on that computer, out of git and chats and off GitHub, never make it in a Job, and delete it when the marks are sent.

```bash
ssh root@SERVER "k3s kubectl -n analysis exec deploy/<release>-analysis -- sb-analysis models score --run pictures-1 'W1A2B3 4ab 7c'"
```

If the page was made with `--models`, this takes the same.

**5. The copies are deleted** by the score, as soon as it is printed. They can go earlier, once the page is open on the computer, since the page holds its own pictures; the marks can be scored afterwards too. In any case within 7 days (D-147):

```bash
ssh root@SERVER "k3s kubectl -n analysis exec deploy/<release>-analysis -- sb-analysis models clear --run pictures-1"
```

**The nightly copy of the database** (03:30) takes along what is there at that time. Copies that are still there then stay in that backup for 30 days at Backblaze, like everything else in it, and deleting them here doesn't change that. So make the page on the day of the run and delete the copies before the night.

**Tried on 48 made-up news cards, ads and notices** in 12 open fonts (1 January 2027): of 100 words it found 82, and 87 of 100 that it gave were right; 85 of 100 Arabic words, 72 of 100 numbers, 63 of 100 Latin words. Decorative fonts are its weak side. About 2 seconds of one processor a picture on a busy machine. Real pictures aren't measured yet.

## A person's marks

How often does each model read a comment's mood as a person does? That decides whether comments can move to a model on a server of our own (the owner's D-172). `sb-analysis models` can't tell: it only shows who agrees with today's model. Built 1 January 2027.

**1. Make the page,** from a computer with the server's SSH key:

```bash
ssh root@SERVER "k3s kubectl -n analysis exec deploy/<release>-analysis -- sb-analysis marks sheet" > marks.html
```

- **What is on it:** 500 comments of the last 3 days that the AI has read, 125 from each platform, each under its post and what a program found in the post's pictures and videos, at most 3 of one post. 50 of them come twice, to see how often the person agrees with themself.
- **Half are drawn by chance** from the 1-in-10 sample, so they stand for all comments. (Since pages are [followed lightly](#reading-the-loud-comments), some of them stand only for what was fetched of their post. Before the next run, such pages have to be left out.) The other half are picked by their wording as ones that models may read differently: laughing (often sarcasm), "but" (often two moods), a question or a prayer for the dead (often neutral), at most three words. No model's answer plays a part, or that model would be measured on its own mistakes. The report keeps the halves apart.
- **Nothing on the page says what any model answered,** nowhere in its source either.
- **The same command makes the same page again.** `--run measure-2` draws new comments. The set and what the service had read in them stay in the database; an erased comment leaves the page, and the other cards keep their numbers.
- **The page holds what people wrote.** Keep it on that computer, out of git and chats, never make it in a Job, and delete it once every line is sent.

**2. Somebody who reads Iraqi Arabic marks it,** about two hours in all. Every tap is saved, so the page can be closed and gone on with. Each part of 100 ends with a line of numbers and letters, nothing of the comments. It can be sent in a chat.

**3. Keep the marks,** one line or several at once, as often as needed (a card marked again gets the new mark):

```bash
ssh root@SERVER "k3s kubectl -n analysis exec deploy/<release>-analysis -- sb-analysis marks save 'measure-1:500+50 1p 2nai 3o 4u'"
```

Or as a Job: `archiveReport.report: marks` with `archiveReport.args: ["save", "measure-1:500+50 1p 2nai 3o 4u"]`. The letters: `p` positive, `n` negative, `o` neutral, `u` can't tell; then `a` advertising, `s` spam, `i` insult.

**Marked in a table instead of on the page** (the owner's D-212): the platform turns the page into an Excel file and the filled file back into these lines. It asks three things more, with letters of their own (since migration 00091):

| Letter | Meaning |
|---|---|
| `h` | hate, against a group |
| `r` | sarcasm |
| `m` | names someone or something |
| `k` | names nobody and nothing |

So `5nhm` is negative, hateful, and names someone. One of the four says that hate and sarcasm were asked, so a card without any of them isn't read as a no. Neither `m` nor `k`: the person left the name open. Lines saved before can be sent again with the new letters; they replace the old ones.

**4. Have the models read the same comments,** before or after the marks (paid, at most `--max-usd` over all runs of `models`; about $2 for these four and today's model twice):

```yaml
archiveReport.enabled: "true"
archiveReport.run: "measure-1"
archiveReport.report: models
archiveReport.activeDeadlineSeconds: 10800
archiveReport.args: ["--run", "measure-1", "--models", "google/gemma-4-26B-A4B-it@none,google/gemma-4-31B-it@none,Qwen/Qwen3.8-27B@none,Qwen/Qwen4-35B-A3B@none"]
```

Every model gets five comments at once, each under its post, and the whole instructions of today.

**5. The report,** counts only, also with only some parts marked: `sb-analysis marks report`, or as a Job with `archiveReport.args: ["report"]`.

- **First line to read:** how often the person gave the same mood the second time. No model can be expected to agree with them more than that.
- **First table:** how often each reads the mood as the person does, of 100 comments, and the range that lies in 19 times of 20. **`by chance`** is the figure for ordinary comments. `as stored` is what the service had read, `asked again` is today's model with the same request as the others.
- **`mixed`** is a mood the models may give and the person isn't asked for (they take the stronger side), so it never counts as right. The last column says how often a model used it.
- **`beside today's model`:** the difference on the same comments with its margin. `can't tell which is better` means that so few comments show none, not that both are equal: look at the margin.
- **The signs:** `40: 31, +5` means that the person said it of 40 comments, the model found 31 of these and 5 others. For comments the models call advertising spam, so the two count as one. `hate` and `sarcasm` are measured only where the person was asked; hate also counts as an insult, since the models have both under one name.
- **Names:** of the comments in which the person sees a name, how many each reading, and our own list of names without any model, calls nameless. That decides whether comments without a name can go to small models alone: at most 5 in 100 may be missed. A private person's name counts as seen where the reading has one, though it never writes the name down; our list doesn't hold private people, so the third column says how many of its misses are only that.

## A small model of our own

How well does a small model that we trained ourselves read a comment, beside a person and beside the big models? (The owner's D-172.) It gives four answers at once: the **mood**, whether it **insults**, whether it is **hate** against a group, and whether it is **sarcastic**. It runs on our own server without a graphics card, costs nothing per comment, and no comment leaves the pod. Built 1 January 2027, **off by default**; nothing live reads what it says.

**1. Build the image** `analysis-classify-trial` of `deploy/docker/Dockerfile` (about 2.3 GB: the two base models and the public comments are in it, each pinned by its SHA-256).

**2. Run the Job,** once `marks sheet` has made the run (before or after the marks; the release must have migration 00089):

```yaml
classifyTrial.enabled: "true"
classifyTrial.run: "1"
classifyTrial.image.repository: <the platform's registry>/sb-analysis-classify-trial
```

- **What it does:** it learns from public comments that people marked, says how well it reads those it left out, then reads the comments of `measure-1` and keeps its answers as one more reader, `small-model`. The log has counts only.
- **What it learns from:** public comments that people marked. Never from our comments and never from another model's answers.

| Answer | Set | Comments | Licence | Of 100 left out, right |
|---|---|---|---|---|
| mood | [IRAQIDSAD](https://github.com/HafedhHameed/iraqidsad), Iraqi Arabic | 13,641 | BSD 2-Clause | 90.1 |
| insult | [MPOLD](https://github.com/shammur/Arabic-Offensive-Multi-Platform-SocialMedia-Comment-Dataset), on Arabic news posts | 4,000 | Apache 2.0 | 84.2 |
| insult | [Egyptian Arabic Hate Speech](https://huggingface.co/datasets/IbrahimAmin/egyptian-arabic-hate-speech), its neutral and offensive texts | 3,600 | MIT | 96.7 |
| hate | MPOLD | 4,000 | Apache 2.0 | 69.6 |
| hate | Egyptian Arabic Hate Speech | 8,169 | MIT | 96.5 |
| sarcasm | [ArSarcasm-v2](https://github.com/iabufarha/ArSarcasm-v2), mostly in Modern Standard Arabic | 15,500 | MIT | 76.3 |
| sarcasm | [iSarcasmEval](https://github.com/iabufarha/iSarcasmEval), marked by those who wrote it | 3,100 | MIT | 79.3 |

- **One model, one reading of a comment, four answers:** they share everything but their last layer. What any of them leaves out to be measured on, none of them learns from.
- **The figures for insult, hate and sarcasm are means of both kinds** (insults found, and ordinary comments left alone), since most comments are neither. The log also gives each kind.
- **Trust MPOLD and a person's marks over the Egyptian set:** many of its comments on religion and race are there twice with a word changed, so a model recognises them.
- **Base:** [CAMeLBERT](https://huggingface.co/CAMeL-Lab/bert-base-arabic-camelbert-da-sentiment), Apache 2.0. A second one lies beside it, [CAMeLBERT-Mix](https://huggingface.co/CAMeL-Lab/bert-base-arabic-camelbert-mix) (same makers, same licence): `classifyTrial.base: camelbert-mix`, a new `classifyTrial.run`, and `classifyTrial.args: ["--run", "measure-1", "--name", "small-model-mix"]`, so that the report shows both. In the platform's comparison of 1 January the base made about one point of difference; more marked comments make more.
- **Not taught:** feelings (joy, anger, fear…), because no public set with a usable licence is good enough, and names.
- **What it takes:** about three and a half hours on four processors, at most 4.6 GB of memory, and no graphics card. Much less time where the processor knows short numbers (`avx512_bf16` or `amx_bf16`); the log says whether it does. It asks for a tenth of a processor, so that everything else goes first; `classifyTrial.priorityClassName` can put it lower still.
- **What it learned is gone with the pod.** A run that broke off learns anew. Nothing is uploaded anywhere.
- **If an answer is clearly worse than when this was tried** (mood under 86, insults under 79 and 92, hate under 60 and 92, sarcasm under 72 on both sets), it stops without reading ours: then something isn't as it was.

**3. The report** is the one of [a person's marks](#a-persons-marks): `marks report` has the line `small-model` in every table.

- **Insults:** On the news comments it finds 76 of 100 insults, and 68 of 100 that it calls one are one. The public comments are about news and partly in other dialects, so a person's marks decide. It says only whether, not how bad: `mild` for every insult.
- **Hate and sarcasm** are measured where the person was asked for them (the letters `h` and `r`). Expect little of both: of the hate in the news comments it finds 42 of 100, of the sarcasm 64 to 77, and of 100 comments that it calls either, 58 or 59 are.
- **`small-model-post`** is the same model reading each comment together with its post (and the comment it answers). It never learnt that: the public comments come without their posts, so it may well be worse. It shows whether the post helps at all, costs nothing, and the same way of asking serves a model that learns from our own marked comments later.
- **Figures on public comments don't carry over.** The platform's own small model, 90 of 100 right on public Iraqi comments, agreed with today's model on only 59 of 100 of ours (1 January 2027; it called 305 of 550 neutral, today's model 130). Which of the two is right, only a person's marks say. So no decision rests on the table above.
- **`-`** in the table of signs: it was never asked for that (advertising and spam). It names nobody either, so it isn't in the table of names.
- **One more reader, `classifyTrial.vectors: true`:** a plain classifier on vectors (`marks vectors`), learnt from the same public comments and measured on the same ones left out. We make a vector of every comment anyway, so if this reads moods well enough, they cost nothing more. It stands in the report twice: `vectors-512` with the part of a comment's vector that ClickHouse keeps, `vectors-1024` with all of it.
  - It costs about a cent, at most ten (`--max-usd`). The public comments and the marked ones go to DeepInfra, which has made the marked ones' vectors before; nothing else does.
  - It runs while the small model learns, in a few minutes. If it fails, the log says so and the small model still reads.
- **Another reader:** `marks classify --run R --url URL --name NAME` asks any server that answers `POST /v1/classify` as [`internal/eval`](../../internal/eval/classifier.go) describes. A name asked again is replaced.

## A method for each task

Could methods made for one task alone take over what today's model does all at once (the owner's direction of 1 January 2027)? `sb-analysis specialists` measures them on the texts of a [trial of models](#other-models-beside-todays), which today's model has read twice: **topics** by comparing vectors, by a reranker and by ready-made classifiers, and **names** by our own list. Counts only. Nothing live reads any of it, and only what it cost is kept.

```yaml
archiveReport.enabled: "true"
archiveReport.run: "specialists-1"
archiveReport.report: specialists
archiveReport.args: ["--run", "full"]
```

- **`--run`** is the run of `models ask` whose texts are measured. Texts that today's model read only once, or that are gone, are left out.
- **The money:** the run stops once it has cost `--max-usd` (1). The first line says the most it is expected to cost. If the money doesn't reach, the last reranker has read only some of the texts, drawn by chance, and its lines say how many. It counts in the $15 for all trials (`--all-usd`), under `specialists:<run>`. Running it again costs the same again.
- **What leaves the server:** the same texts as the live vectors, to the same provider. The rerankers, `Qwen/Qwen3-Reranker-0.6B` and `-4B`, get them together with the topics' names. `--rerank ""` leaves them out: then it costs about a cent.
- **Each line has its number and says all it is about,** so a log may sort them.

**Topics by vectors.** The text's vector against one of every topic's name (English and Arabic, with the topic above it; the list has no descriptions).

- **`of N topics that both readings gave, among the nearest 5 / 10 / 20 / 40`** is the figure that counts: what isn't among the nearest can't be chosen afterwards, whatever chooses.
- **`every topic that either reading gave`:** in so many texts a request that lists only the nearest 40 topics, and not all 483, would lose nothing that today's model found in either reading.
- **`text as stored`** needs no new vectors: ClickHouse has them (a comment's with its first 512 values; only the first 1,500 letters of a long post). The other ways need a vector more for each text.
- **`text with its post`:** what a comment is about often stands in its post alone.
- **`(the rerankers get these)`** is the way that found most, for posts and for comments.

**`topics beside today's`** compares as [`models report`](#other-models-beside-todays) does, with today's first reading. Look at `today's model again` first: no method can be expected to come closer than that. `of today's 800 topics 60.0%, others besides 300` means that it found 60 % of them and gave 300 that today's didn't.

- **The rules are fixed before the run** (the best one, the best two, a score over 0.5 or 0.9) and aren't fitted to today's answers: that would be learning from them. The right line comes from a person's marks.
- **A reranker reads the text once for every topic it scores.** With 40 topics for each of 540,000 texts a day that is about 4 billion tokens a day, more than all text reading costs today. So look at the results for the nearest 5 and 10.
- **`scores`:** how far those of the right topics and of the others lie apart. Where the upper tenth of the others is above the middle of the right ones, no line separates them.

**Names by our own list.** Code finds the spellings of the list in a text, as it does for the hints that today's model gets.

- **`by a clear name`:** a spelling that means only this one. **`by an ambiguous one`:** it can mean something else ("زين" is also "fine").
- **`neither`** counts what code finds and both readings left out. With clear names, either today's model missed it or the spelling isn't as clear as the list says; with ambiguous ones, the word may simply mean something else there.
- **`clear finds that neither reading gave | place: 900 of 1200`** says what these are, by sort: the name's type, how long its spelling is, whether it stands only in hashtags, also in the page's own name, or only after the first 1,500 letters, and whether it is found in over 5 % of the texts. `none of these` are the finds that nothing excuses: more than 3 letters, in the text itself and near its beginning, not the page's own name, not a frequent one, not only inside a longer name of the list ("Baghdad" in "University of Baghdad"). What neither reading gave of them is the most that can really be missing. `several words, a person, organization, media outlet or brand …` are those that code could count as named in a text without asking a model: how many there are, and how many of them both readings leave out. `names of our list in today's first reading` is what to compare that with. The last of these lines says whether a few names make up most of them. Long or several words are hardly ordinary words; one word of up to 3 letters may be.
- **`--names-only`** measures only this part. It asks nobody and costs nothing: `["--run", "full", "--names-only"]`. Of the clear names that neither reading gave it also says how many a client follows (marked so in our list, or among the names the portal has sent, `portal.tracked_names.v1`; the line is missing when there are none), and how many stand in texts of which a reading holds 12 names, the most kept: those may have been cut (until 2 January 2027 in the answer's order). And it says by type which names both readings gave although the text doesn't have them: only around it (its post, the comment it answers, the page's name), or nowhere.
- **`only around it`:** the name stands in the post, the page's name or the comment it answers. **`our list doesn't have`:** lost without a model.
- **Today's model sees what code finds** before it answers, so it agrees with the list more than a person might.
- **The mood toward a name** has no method of its own. The last line says how often it is simply the whole text's mood.

**`comments without a name`** are the comments in which neither of today's readings found one. Every part that measures topics counts them by themselves, too: names are the harder task, so small models could take these comments over first. **`the topics of its post`** is what a comment would get if nobody looked at it: its post's live topics, without cost.

**Ready-made topic classifiers** (the master, 1 January 2027). Open models that say how well a topic fits a text and were never shown one of ours. They run in the Job, on our own processors, and no text leaves it for them. The same Job as the [small comment model](#a-small-model-of-our-own) runs them, with another image: build the target `analysis-topics-trial` of `deploy/docker/Dockerfile` (about 4 GB), then

```yaml
classifyTrial.enabled: "true"
classifyTrial.run: "topics-1"
classifyTrial.image.repository: <the platform's registry>/sb-analysis-topics-trial
classifyTrial.args: ["--run", "full"]
```

- **What is paid:** only the vectors that choose the candidates, as the live job makes them: about a cent, under `--max-usd`.
- **`topics to choose from`:** for each text the 40 topics nearest to its stored vector, and for a comment its post's, too. `of N topics that both readings gave, 80% are among them` is the most that any classifier can find.
- **`gliclass-multilang-mini`** (Knowledgator; Apache 2.0) reads a text once with all its topics. It was set up for 25 labels at once, so each wording also runs `in two halves`.
- **`multilingual-zeroshot-base`** (Horizon Labs; Apache 2.0) reads a text once for each topic, as a reranker does. Its makers advise English sentences for every language, so one of its three wordings is English.
- **The rules** are the rerankers'. `over 0.5, at most three` is the models' own middle line.
- **`multilingual-web-topic-format-base`** (Horizon Labs; Apache 2.0) knows 24 topics of web pages and none of ours. **`areas beside today's`** says how often its topic means the right area of our list: `learnt on the other half` counts on half of the texts what each topic means and tries it on the other half, both ways round. That is counted from today's readings, so it is for this measurement only and isn't kept or shown. `by a list made by hand` needs no reading. Compare both with `always the most frequent area`.
- **`speed`** is that of `classifyTrial.threads` processor threads. Tried here on ten short made-up texts with 40 topics each, on four threads: GLiClass 0.6 to 1.2 seconds a text, the zero-shot model 1.6 to 2, the one with its own topics 0.04. So the 947 texts take about two and a half hours, longer if many are long; at most 2.6 GB of memory.
- **The bars, set before the run:** to stay in, 5 points above the reranker (58.2 of 100 posts and 43.8 of 100 comments with a topic in common). Good enough as it is: 57 of 100 comments. The 24 topics: the right area for 60 of 100.
- **A model that has learnt our topics** can take the place of GLiClass: a folder with its files under `/models`. The server finds out by itself what kind it is (`deploy/topics/server.py`).

**Which open model could teach topics.** A small model of our own needs labels to learn from: a person's, or an open model's whose licence allows it. Today's model may not teach (its terms). `--teachers` has open models name the topics, and nothing else, of the same texts, and then measures only that:

```yaml
archiveReport.enabled: "true"
archiveReport.run: "teachers-1"
archiveReport.report: specialists
archiveReport.activeDeadlineSeconds: "10800"
archiveReport.args: ["--run", "full", "--max-usd", "3", "--teachers", "deepseek-ai/DeepSeek-V4.1-Flash-1214@none,XiaomiMiMo/MiMo-V2.6-Flash@none"]
```

- **A model** is written `MODEL[@EFFORT]`; `@none` turns its thinking off. It needs a price in `analysis.pricing`. The texts go to the provider of the other trials (`--provider`), 20 a request, posts and comments apart, each with its page's name, its post and the comment it answers.
- **The money:** `--max-usd` is for all of them together, and the first line says what they cost at most. The cheapest reads first. If the money runs out, a line says so, and the dearest has read only some of the texts, drawn by chance.
- **The answers are kept** under `teachers:<run>` like those of any trial. Running it again asks only what is missing: another model can be added to the list, and the report is made anew from all. `--max-usd` counts what the run has cost already.
- **`asked`:** each model's requests, tokens, time and cost. `(free)`: it can't be held to our form, so it was asked without.
- **`topics`:** each model beside both of today's readings. Look at `today's model again` first, as above. `of these topics 90% are in one of today's readings or both` says how many of its topics today's model would sign; `of the 800 topics both of today's readings gave, 70%` says how many of the sure ones it finds. A teacher needs both.
- **`both say`:** what two models say together, the surest pair first. Two teachers that agree make a better label than one, but they agree on fewer texts.
- **It is measured against today's model, not the truth.** Where a good teacher and today's model differ, either may be right; only a person's look at some of those texts tells.

## Changing the speech model

**In production the small Cohere model writes the transcripts since 27 December 2026** (the owner's yes), and Whisper keeps running as the way back. Built 22 December 2026 (the master's request), off by default in the chart. Two other models are ready in `values-production.yaml` under `modelServers`: `cohere` (the small version of Cohere Transcribe 2.0, nano) and `cohere-large` (the large one). **The small one goes first** (the owner, 22 December 2026); the large one stays ready. Why these two: [`evaluation.md`](../analysis/evaluation.md).

**Tested on 22 December 2026 with public clips in a development container** ([`evaluation.md`](../analysis/evaluation.md), "The converted models"): with this engine both are as accurate as the published models. The large one makes about 3 points fewer word errors, but is slow on a processor (1.7 to 1.8 times real time with 4 cores, nano 4.9 to 5.8). When to switch is the owner's last yes, after the checks below.

**Before the switch, on the real server:** the speed, the memory next to its limit, and 30 of our own videos next to Whisper's transcripts, read by someone who understands Iraqi. "The check before the switch" below gives all three.

**To switch:**
1. Start the server: `modelServers.cohere.enabled: true`. It downloads the model once (about half a gigabyte; the large one 2.3 GB) and becomes Ready. Whisper still does the work.
2. When it is Ready, name it: `speechServer: cohere` (`cohere-large` for the large one). The chart then sets the address, the model, one video at a time and a call of up to 20 minutes, as for Whisper.
3. The workers restart by themselves. Then check that the new model really writes: `sb_analysis_transcriptions_total{provider="cohere"}` rises, and `provider="whisper"` stands still.

**A changed setting restarts the workers** (since 26 December 2026): the checksum on their pods covers the whole config file. Up to `0cb9843` it left out `speechServer`, `speechCompare`, `modelServers` and `faces.enabled`: the setting was in the file, but no worker had read it, and nothing said so. With such a version, restart both by hand after each of these changes, also on the way back:

```bash
kubectl -n analysis rollout restart deploy/<release>-analysis deploy/<release>-analysis-media
```

Turning a server on in `modelServers` also restarts them, because it becomes a provider in that file.

**The sound goes there in pieces** (`splitSeconds: 34` in the server's entry, which sets `analysis.media.video.stt_split_seconds`). These models hear 35 seconds at a time, and llama.cpp refuses more. Whisper gets the whole sound, as always.
- **How it is cut** (rule `pause-1`): at most 34 seconds, in the middle of the longest pause of the last 10. Silent pieces (nothing louder than −55 dBFS), and a rest under a fifth of a second, aren't sent. A trace of noise, too quiet to hear, is added, because nano writes nonsense on complete silence.
- **If one piece fails, the whole try fails** and the video comes back later, as for any failed transcription. No transcript has a hole.
- **The stored result says so:** `transcript_pieces` holds the rule, the pieces sent, those skipped, and those at the text limit. The published transcript doesn't (the contract has no field for it).
- **Counted:** `sb_analysis_speech_pieces_total{model,outcome}`, with `sent`, `skipped` and `at_limit` (part of `sent`). Failed tries are in `sb_analysis_transcriptions_total{provider,outcome="error"}`, as for Whisper.

**When `at_limit` rises:** a piece's text stopped at 600 tokens, about three times what half a minute of fast speech needs. The model lost the thread there, and that text breaks off or repeats itself. A few are normal with music. Above about 1 in 100 pieces sent over a day (a starting value, not measured on our videos):
1. Look at `sb_analysis_transcripts_cut_total` for the same model. If it rises too, the model is repeating itself.
2. Check that the server's arguments still have `--temp 0`, and that neither its image nor its model has changed.
3. If both are as they were, go back to Whisper (below) and look at the videos concerned: their stored results have `at_limit` in `transcript_pieces`.

**To go back:** `speechServer: ""`. Whisper's servers keep running all along, so nothing has to start first. Turn them off only once the new model has proved itself.

- **Which model wrote a transcript:** `transcript_source` holds the model's full name (`ggml-org/cohere-transcribe-2.0-nano-GGUF`, for example), in the stored result and on `analysis.media.v1`. `analysis.provider_requests` has the server's name too.
- **Old transcripts stay as they are.** Only videos analysed after the switch use the new model.
- **A server that is off can't be named:** the chart refuses to render, so a half-made change never reaches the workers.
- **Memory:** llama.cpp keeps earlier requests to reuse them, up to 8 GiB unless told otherwise. That does nothing for speech, and it got the server killed for its memory once (28 Dec, 21:27). `env: {LLAMA_ARG_CACHE_RAM: "0"}` turns it off, in the chart's values for both models since 29 Dec.
- **After its first day** (28 Dec, 00:05, to 29 Dec, the platform's count): no errors; 51 of 2,973 pieces (1.7 %) stopped at the text limit, and 101 of 1,379 videos (7.3 %) had a transcript cut short.
- **Both models are Arabic here:** `stt_language: ar` is sent as for Whisper; empty lets the model tell the language itself.
- **On a graphics card later:** `device: cuda` with llama.cpp's CUDA image, or vLLM, in the same entry. The switch doesn't change.

### The check before the switch

Built 22 December 2026 (the master's yes), **off by default**. While Whisper does its work as always, the other model hears some of the same videos too. A person then says which text is better. Nothing that is stored or published for a video changes.

It needs 2 processors (up to 4), 2 GiB of memory (up to 5) and 5 GB of disk for the small model while it runs.

**1. Start the server:** `modelServers.cohere.enabled: true`. Then wait until it is Ready (the model is downloaded once):

```bash
kubectl -n analysis rollout status deploy/<release>-model-cohere --timeout=30m
```

**2. Start the comparison:** `speechCompare: cohere`. The chart refuses a server that is off. The workers restart by themselves (up to `0cb9843` not: see above).

**3. See how far it is:** counts and speeds only, both models on the same videos.

```bash
ssh root@SERVER "k3s kubectl -n analysis exec deploy/<release>-analysis -- sb-analysis speech-compare report"
```

**4. The memory:** the most the server has used, in bytes (its limit is 5 GiB; the figure can include the model's file in the cache).

```bash
ssh root@SERVER "k3s kubectl -n analysis exec deploy/<release>-model-cohere -c model-server -- cat /sys/fs/cgroup/memory.peak"
```

**5. Get the reader's page,** from a computer with the server's SSH key. Only the page goes to standard output; every message goes to standard error.

```bash
ssh root@SERVER "k3s kubectl -n analysis exec deploy/<release>-analysis -- sb-analysis speech-compare sheet" > speech-sheet.html
```

- It is one file that loads nothing from outside, in Arabic, for a computer or a phone. Each video has a link to its post, both texts as A and B, and four answers: A, B, equal, both bad. Which model is A changes from video to video, and the page doesn't say.
- **It holds what people said.** Keep it on that computer, out of git and chats and off GitHub, and delete it when the marks are sent.
- An error, or no video yet: the file stays empty and the reason is on the screen.

**6. The marks:** the page makes one line, such as `1A 2= 3B 4x`, with no text of any video. It can be sent in a chat.

```bash
ssh root@SERVER "k3s kubectl -n analysis exec deploy/<release>-analysis -- sb-analysis speech-compare score '1A 2= 3B 4x'"
```

It says how often each model won, and in words whether that decides it. With 30 videos only a clear difference shows: if one text is better in all 30, one model needs 21 of them. With 20 such videos it needs 15. So the page can be read before all 30 are there: later videos get new numbers, and marks already given stay valid.

**7. Turn it off:** `speechCompare: ""`, and `modelServers.cohere.enabled: false` unless the switch comes next.

**Which videos** (the master, 22 December):
- Whisper found speech in it. Platform captions, and videos that are probably Kurdish, aren't compared.
- At most 2 per account (`config.analysis.media.video.compare.per_account`). Where a few accounts bring most of the videos, `account_full` rises and the 30 come slowly: a higher value fills them sooner. It also counts for a comparison that has already begun. **More of one account say less:** its videos often sound alike. So `report` prints the most from one account, and `score` says how the accounts went and whether the decision still holds without the one that counts most for it.
- Only videos on their way through the worker: once a video's result is stored we acknowledge its file, and its collector deletes it (within 10 minutes at the latest). Videos read before can't be compared any more.
- At least 8 of the 30 longer than a minute, and at least 8 with music or noise behind the speech. The last places are kept for these. **Music can't be told from a crowd or traffic:** the check looks at whether something fills the pauses between words. On public recordings with their own music and noise mixed in, it found 7 in 10 at 10 dB under the voice, and was wrong about 1 in 20 without them.
- At most 3 minutes long, because a person listens to all of them, and with a post that can be linked.

**When it waits or stops:**
- One video at a time, over all workers. While the model is busy, other videos are left out, so it never has a queue.
- While more than 5 videos of new posts wait for Whisper, no video is sent to it. If that queue never gets so short, the comparison never begins, and `report` says how many wait. Old posts' videos don't count (since 26 Dec): they wait by design, for days when there are many. They can be among the 30.
- It stops at 30 videos, or 72 hours after the first one. An erased video makes its place free again; its number isn't used twice.
- `sb_analysis_speech_comparisons_total{outcome}` counts it all: `ok`, `failed`, `timeout`, and why the others were left out (`busy`, `behind`, `account_full`, `kind_full`, `not_suitable`, `over`, `unreachable`).
- To run it again with more videos: raise `config.analysis.media.video.compare.videos` (at most 100) and `stop_after`, which counts from the first video.

**What is kept:** `analysis.speech_comparisons` holds both texts, both times, the length, and which text the page calls A. No account ID is in it. Each row goes with its video's analysis, so an erasure that removes one removes the other. Only `sheet` prints a text; logs, metrics, `report` and `score` never do.

## Model servers of our own

Built 22 December 2026 (the master's request), to test open models and later run them in place of paid ones. **None run by default, and no route uses one.** The template has never run on a real card yet. The first two entries are speech models on CPU ("Changing the speech model"); two more wait for a card ([Two servers on one card](#two-servers-on-one-card)).

One entry under `modelServers` in the chart's values is one server, with its own Deployment, volume and Service (`http://<release>-model-<name>:8000`). The engine is any public image with an HTTP health check: vLLM on a graphics card, llama.cpp on CPU.

A model on the graphics card, read by an OpenAI-compatible engine:

```yaml
modelServers:
  post-model:
    device: cuda
    gpuMemoryShare: 0.8
    image: {repository: vllm/vllm-openai, digest: "sha256:<digest>"}
    model: {id: <owner>/<name>, revision: <commit, 40 characters>}
    args:
      - --model=$(MODEL_PATH)
      - --served-model-name=$(MODEL_ID)
      - --gpu-memory-utilization=$(GPU_MEMORY_SHARE)
      - --max-model-len=16384
```

The same kind of model on CPU, with llama.cpp. Slow, but enough to measure accuracy:

```yaml
modelServers:
  post-model-cpu:
    image: {repository: ghcr.io/ggml-org/llama.cpp, digest: "sha256:<digest>"}   # its "server" image
    # llama.cpp's image can't download the model: Speaches' CPU image does.
    fetchImage: {repository: ghcr.io/speaches-ai/speaches, digest: "sha256:<whisper.image.digest>"}
    model: {id: <owner>/<name>-gguf, revision: <commit>}
    files: ["<one size>.gguf", "mmproj-<one size>.gguf"]
    args: ["--model", "$(MODEL_PATH)/<one size>.gguf", "--mmproj", "$(MODEL_PATH)/mmproj-<one size>.gguf",
           "--alias", "$(MODEL_ID)", "--host", "0.0.0.0", "--port", "8000"]
```

- **Pinned:** the image by digest and the model by commit; anything else is refused when the chart renders. The init container downloads that commit once, checks each file against Hugging Face's checksum, and the server then runs offline. A model that brings its own code (vLLM's `--trust-remote-code`) therefore runs only the code of that commit: read it before pinning.
- **Only what is needed:** `files` limits the download. GGUF repositories hold the same model in many sizes. Give the volume (`storage.size`, default 40Gi) room for two versions if the commit will change: the old one is removed only after the new one is in place.
- **On a card** (`device: cuda`):
  - the server asks for one `nvidia.com/gpu`, which is a share of the card when the NVIDIA device plugin divides it (time-slicing);
  - it uses the RuntimeClass `nvidia`, tolerates the taint `nvidia.com/gpu`, and in production goes to the node labelled `securebrand.io/role=gpu`.
- **The card's memory is not divided for us.** Each server sees all of it, so each states its part in `gpuMemoryShare` and **must be given it in its arguments**: `--gpu-memory-utilization=$(GPU_MEMORY_SHARE)` for vLLM. The chart refuses shares that add up to more than the card. `whisper`, `faces` and `embed` aren't counted: they run on CPU.
- **As a provider:** each entry becomes `analysis.providers.<name>` (turn it off with `provider: false` for a server without OpenAI's API). Timeouts, prices and limits go in `config.analysis` as for any provider. To use it, a route names it. Such a server has no batch API: with `concurrent` above 0 the batch lane's items are read all the time, many requests side by side ([Comments on a server of our own](#comments-on-a-server-of-our-own)); without it, one after another every `batch.submit_every`. That is a separate change, each with the owner's yes.
- **If the server is away:**
  - posts, images and comments go to the route's `fallback_provider`, at the real-time price (twice the batch price): set the route's `daily_usd` first;
  - embeddings wait, because two models' vectors can't be compared;
  - speech waits, or near its deadline a video goes on with its frames only. Audio doesn't leave our servers.
- **Our own images can't be pulled on the GPU server yet** (the platform's registry listens on the main server only; the master, 22 December). Public images work.
- **Never put a key or token in `env`:** values are in git. A model that needs a Hugging Face login isn't supported.

**Where a server may run:** `whisper`, `faces` and `embed` also take `nodeSelector` and `tolerations` (empty: anywhere).

**Turning one off:** `enabled: false`, or remove the entry. Its volume holds only the downloaded model.

### Comments on a server of our own

Built 1 January 2027 (the owner: "find the best way to move to our own gpu server as soon as possible"). **Off: no route names one, and nothing is ordered.** Which model is good enough comes from [a person's marks](#a-persons-marks); whether one card is fast enough, from the load test below.

The provider is `textserver` in `configs/default.yaml`. What a provider of our own can be told (`config.analysis.providers.<name>`):

| Setting | What it does |
|---|---|
| `server: vllm` | It is a vLLM server of ours. Short answers (`analysis.answers.skip_empty`) work; a route's `thinking: "off"` goes with each request (without that Qwen thinks before every answer, and Gemma does once an effort is named); what it reads costs nothing and waits for no budget. |
| `concurrent: 16` | How many requests go to it at once, all routes together. 16 is a guess for a card with 24 GB; the load test shows the right number. `0`: no limit, and the comments go one request after another every 10 minutes. |
| `timeout: 600s` | One request. The more at once, the longer each takes. |
| `max_retries: 0` | Our loop tries again itself. |

- **How the comments go:** as fast as the server answers, all day, platforms taking turns, 20 or 40 to a request as in the batches. There is no wait for a batch any more. Urgent comments go first in our queue, and share the same places.
- **The server is down:** the comments wait where they are, and lose no try. After a few failed requests nothing is sent any more. One request at a time then tries whether it is back: after 2 minutes, then twice as long each time, at most every 30. `sb_analysis_queue_oldest_seconds` grows, and its alerts fire.
- **A `fallback_provider` on the route is paid in real time,** twice the batch price, and only while the day has money. Leave it empty for now: the way back into the batches is the next step.
- **The fixed part stays the same:** instructions and topic list come first and are byte for byte the same in every request (a test holds that), so the server reads them once and keeps them ([vLLM: automatic prefix caching](https://github.com/vllm-project/vllm/blob/main/docs/features/automatic_prefix_caching.md), on by default).
- **On the server:** `--served-model-name` is the route's `model`. `--max-model-len` has to hold the instructions with all topics, the comments and the answer: start with 32768 (a request that is too long is refused, and the load test prints that). `--enable-prompt-tokens-details` lets it say how much it had kept. How thinking is turned off: [vLLM: reasoning outputs](https://github.com/vllm-project/vllm/blob/main/docs/features/reasoning_outputs.md).
- **Its key:** `SB_ANALYSIS_ANALYSIS__PROVIDERS__TEXTSERVER__API_KEY`, in the Secret, never in git.

**The load test, before any route names it.** It sends the real instructions with comments made up for it (nobody's words), keeps nothing and costs nothing. It refuses any provider that isn't `server: vllm`.

```yaml
archiveReport.enabled: "true"
archiveReport.run: "load-1"
archiveReport.report: server-load
archiveReport.activeDeadlineSeconds: 7200
archiveReport.args: ["--model", "<the served name>", "--skip-empty", "--need", "454000"]
```

- **It measures 4, 8, 16 and 32 requests at once** (`--at-once`), three rounds each, and prints for each: tokens a second, how long a request took, tokens written about a comment, the share of comments without a readable answer, comments a day at that pace, and how much came from what the server had kept.
- **`--need`** is the comments a day it must read (454,000 on 1 January). `its time` is the share of the day they take: over about 70 % leaves nothing for a busy evening.
- **Read it like this:** take the number at once after which tokens a second hardly grow, and put it in `concurrent`. More than 1 in 100 unreadable: not good enough, whatever the speed.
- **Run it with and without `--skip-empty`** to see what short answers save with this model.

**The same for pictures and videos.** `--pictures` sends our own stored pictures of the last three days (`--days`), one a request, as the image route does:

```yaml
archiveReport.run: "load-pictures-1"
archiveReport.report: server-load
archiveReport.activeDeadlineSeconds: 7200
archiveReport.args: ["--model", "<the served name>", "--pictures", "--need", "43000"]
```

- **The pictures go to our own server alone,** since the test refuses any other. Nothing is kept and nothing is paid.
- **Each is asked about once,** because vLLM keeps what it has read of a picture. The usual 4, 8, 16 and 32 at once with three rounds need 181 pictures whose files are still there; the test says so if there are fewer.
- **`--need`** is the pictures a day (about 43,000 on 1 January). A video's request has up to 8 frames and isn't measured here: count on more reading for each.

**How good the model is with pictures,** beside today's model ([Other models beside today's](#other-models-beside-todays)):

```yaml
archiveReport.run: "pictures-own-1"
archiveReport.report: models
archiveReport.activeDeadlineSeconds: 10800
archiveReport.args: ["--run", "pictures-own-1", "--pictures", "300", "--provider", "textserver", "--models", "<the served name>"]
```

- **A new `--run`:** an earlier run's files are mostly deleted by the next day. Only today's model is paid, in real time and twice for each picture; the Job prints the most it can cost before it asks.
- **Our own server's model needs no price** and costs nothing, also when `analysis.pricing` has one for the same name at DeepInfra. It is told not to think, as a route does; `@low` and the like let it think.
- **Small writing:** Gemma 4 sees a picture as at most 280 tokens unless it is told otherwise. vLLM's `--mm-processor-kwargs '{"max_soft_tokens": 560}'` (or 1120) shows it more, and takes longer. Try the trial with both before judging how it reads writing.

### Two servers on one card

Built 2 January 2027 for the test days on a rented card (the owner: "i need to move to the gpu server"). **Both are off in `values-production.yaml`, and neither has run on a card yet.** They share one card of 20 GB or more: `speech-card` (Cohere Transcribe 2.0, the large one) and `textserver` (Gemma 4 12B in Google's own 4-bit files, for texts and pictures). Both use vLLM v0.36.0 from Docker Hub, and both models are Apache 2.0 and public.

Turn on one after the other, because each measures the card's free memory while it starts:

```yaml
modelServers.speech-card.enabled: "true"
```

Once that one is Ready:

```yaml
modelServers.textserver.enabled: "true"
```

- **Each of these changes restarts the workers,** because a server becomes a provider in their config file. Nothing is sent to either until a test or a route names it.
- **The first start takes a while:** about 10 GB for the image, then 4.3 GB and 10.3 GB for the models.
- **Then, in this order:** the load test with `--model google/gemma-4-12B-it-qat-w4a16-ct`, the one with `--pictures`, and the 300 pictures (all in [Comments on a server of our own](#comments-on-a-server-of-our-own)); for speech, `speechCompare: speech-card` ([The check before the switch](#the-check-before-the-switch), with its name in place of `cohere`).
- **The parts of the card's memory (0.28 and 0.66) are estimates.** If a server says it has no room for its cache, the model and its part don't fit: on a card with more memory, lower the parts only if something else shares it.
- **After a restart of the whole machine both start at once.** One of them may then stop for lack of free memory; Kubernetes starts it again.
- **No texts in the log:** vLLM writes one line a request, with address, path and status. It writes texts only if told to (`--enable-log-requests` with the log level DEBUG, `--enable-log-outputs`, `VLLM_DEBUG_LOG_API_SERVER_RESPONSE`), and an error's details with `--log-error-stack`. Never set these. This comes from reading v0.36.0: look at the log after the first test request.
- **Nothing is reported to vLLM's makers:** by default it sends them the model, the card and its settings. The chart turns that off for every server on a card (`DO_NOT_TRACK`, `VLLM_NO_USAGE_STATS`).
- **Another model in its place:** one at a time, by `modelServers.textserver.model` (`id` and `revision`, the commit). It downloads beside the old one, so `storage.size` must hold both.

**Check first on a real card:** the pod becomes Ready; `nvidia-smi` shows the memory each server really takes next to its share; and a server restarted while the others run still finds its share free.

## Dead letters

Items that failed `analysis.limits.max_attempts` times are in `analysis.dead_letters` with the last error, and `sb_analysis_dead_letters` counts them.
1. Read the errors: `SELECT route, left(error, 120), count(*) FROM analysis.dead_letters GROUP BY 1, 2 ORDER BY 3 DESC;`
2. Fix the cause (a schema change, a model that keeps truncating: raise the route's `max_tokens`).
3. Queue them again: `sb-analysis replay-failed [--route comment] [--reason "credit balance"] [--since 24h]`. `--reason` takes only items whose last error contains that text, `--since` only those given up that long ago or later. With `--count` it only counts them. At most 10,000 a run (`--limit`). They go through the batches, not as urgent ones.

## Refusals

The model's safety classifiers can decline content (violence, hate).
- A refused group is retried item by item. A refused single item goes to the route's fallback provider if one is configured, and is otherwise stored with `refused = true` (neutral, no entities).
- A refusal rate above 2% (`AnalysisRefusalsHigh`) skews toxicity and sentiment statistics: configure a `fallback_provider` for the comment route, and report the rate in the evaluation.

## Provider outage

Every provider has a circuit breaker.
- **Real-time lane:** while the breaker is open, requests go to the route's `fallback_provider` / `fallback_model`, recorded with `fallback = true`.
- **Batch lane:** waits and retries every 5 minutes, without counting attempts.
- `sb_analysis_fallback_total` over 5% (`AnalysisFallbackShareHigh`) means results from two models are being mixed: trends are less comparable for that period.

API keys come from the environment: `SB_ANALYSIS_ANALYSIS__PROVIDERS__ANTHROPIC__API_KEY` (and `__OPENAI__`, `__GEMINI__`).
- **Compose:** in `deploy/analysis/analysis.env` (mode 600).
- **Kubernetes:** in the `secretEnv` Secret.

A 401 in the logs means the key is missing or revoked.

## No credit at the provider

`AnalysisNoCredit`: the provider refuses every paid request, because the account's balance is used up or one of its spending limits is reached. **Top up the account or raise the limit.** Nothing else is to be done: no restart, no setting.
- **Meanwhile nothing is read, and nothing is marked as read or failed.** Texts, pictures, videos and keywords go back to their queues with every try they had. No other provider steps in. Faces, speech to text and the vectors go on.
- **It goes on by itself.** Each process asks again with one request every 5 minutes. The first one taken lets all go again. A picture or video looked at during the pause comes back within half an hour. The alert ends up to 15 minutes later.
- **What can be lost:** a picture or video whose 72 hours end during the pause, since its collector deletes it then.
- **A batch sent before the pause:** the answers it has are stored. Its requests refused for the balance go back like the rest, and its pictures wait for another batch instead of being read alone at twice the price.
- **How it is recognised** (`provider.Refused`): status 402 or a `billing_error`; a 400 that says "credit balance is too low" or that the "specified API usage limits" (also the workspace's) are reached; a 429 with the code `enforced_spend_limit_reached` (the month's limit of the account's tier, until the 1st of the next month). The provider doesn't document the words of the 400s. If it changes them, requests fail as any other 400 does: look for `status 400` in the log.
- **To see it:** `the provider's account has no credit left` in the log, once, and `the provider takes paid requests again` at the end; `sb_analysis_provider_no_credit_timestamp_seconds{provider}` is when a request was last refused for it; `sb_analysis_media_total{outcome="no_credit"}` counts files put back.
- **The budget** is another matter: `analysis.budget.daily_usd` is our own limit for a day ([Budget](#budget)).

## The object storage is down

Files come from the object storage (S3; Garage in production), and the faces cut out of them go there. Only the media workers need it: posts, comments, batches that were sent, and publishing go on without.
- **No file is lost for it.** While the storage answers for no file, the files go back to the queue with every try they had, and so do commenters' pictures, whose faces are still to be looked for. Nothing is claimed for 30 seconds at a time, then the storage is asked again. It goes on by itself once it answers.
- **Before 1 January 2027** each file used its five tries in about 15 minutes and was given up, and a commenter's picture was acknowledged without its faces. With an older version, stop the media workers for a planned stop: `components.analysis-media.replicas: "0"`, and back to `"1"` only once the storage answers.
- **One file the storage can't give,** while it answers for others, loses its tries as any failure does (a broken or half-deleted object).
- **A media worker that starts meanwhile** waits for the storage before it takes a file (`the media worker starts once it does` in the log); the pod isn't ready until then. Together with other roles in one pod it starts without faces, as before (`faces off`).
- **What can be lost:** a file whose 72 hours end meanwhile.
- **To see it:** `the object storage doesn't answer` in the log, once, and `the object storage answers again` at the end; `sb_analysis_media_total{outcome="storage_unavailable"}` counts files put back.

## Rate limits

`analysis.providers.<name>.rps` caps the requests a second to a provider. With `valkey` set (production: the platform's `VALKEY_*`), the cap is shared by every pod: four pods together send at most `rps`. Valkey's own clock decides, so the pods' clocks don't matter. Without Valkey, each process limits itself.
- **Valkey unreachable:** each pod falls back to `rps / analysis.rate_limit.fallback_divisor` (4) and counts `sb_analysis_rate_limit_fallback_total`; the service keeps running. With more pods than the divisor, the provider sees more than `rps`, and its 429s are retried. Fix Valkey, or raise the divisor to the number of pods.
- **Too slow:** a provider's queue grows while `rps` is reached: raise `rps` within the provider's own limits (the Anthropic console shows them).

## Budget

`analysis.budget.daily_usd` caps spend per Iraq day; `analysis.routes.<route>.daily_usd` caps one route. Spend is measured from real token usage at list prices (`analysis.pricing`), plus speech-to-text minutes at the transcription model's `per_minute` price (logged as `video` requests of that model; an own Whisper server is priced 0).
- **No cap only on purpose:** outside `service.env: dev`, a `daily_usd` of 0 (no cap) stops the service at start with an error, unless `analysis.budget.allow_unlimited: true` is set.
- **Production: $60 a day, a hard stop** (the owner, 11 November 2026; D-052, raised from $10, D-031): `daily_usd: 60`, `urgent_exempt: false`.
  - **Caps per route:** `comment` $30, `post` $12, `image` $18, `video` $12. Images and video together stop at $30, so comments and posts keep at least $30 (about 230k items a day at the measured $0.13 per 1,000). Comments and posts together stop at $42, so media keeps at least $18. Room one side leaves goes to the other, up to its caps.
  - **At the cap:** every paid call waits until 00:00 Iraq time: real-time and batch items, images and videos, and the topic and entity curation.
  - **To see it:** `sb_analysis_budget_paused` is 1, and `AnalysisBudgetReached` fires.
  - **Models:** Claude Haiku for everything, with escalation and audit off. The own Whisper server is free, so it isn't limited.
  - `TestProductionConfig` fails if production's settings drift from that.
  - The pilot kept $5 a day.
- **Batches count at their estimate until they come back** (usually within an hour, at most 26 h), then at their real cost. No discount: the estimate itself is made accurate, so the cap stays a ceiling (the master, 11 Nov).
  - **The estimate** (`provider.Pricing.Estimate`, `pipeline.estimate`) prices a request's prompt (system prompt and schema, marked for caching) at the share its route's answered requests read from the cache over the last day, and the rest as cache writes; its item text as input; its output at the route's measured tokens per item over the last day (`store.RouteMeasures`, read every 10 minutes, from at least 100 answered requests).
  - **Without a measure** (a new route, or under 100 answered in the last day): output at 150 tokens an item (`pipeline.DefaultOutPerItem`) and the prompt as a cache miss, the dearest case.
  - **Sizes:** the prompt runs about 1.75 bytes a token (11 Nov: 23,237 bytes read from the cache as 13,238 tokens), item text is counted at 2 bytes a token (mostly Arabic, on the high side). The old estimate assumed 3, so it read the prompt as about 7,700 tokens.
  - **Example, 11 Nov:** a one-comment batch request on Haiku cost $0.000113 (13.2k tokens read from the cache, about 205 input, 148 output). Estimated with the cache read: about $0.000115. As a miss: about $0.000875.
  - **The worst case** of every request, its prompt written to the cache, is stored with it (`provider_requests.est_max_usd`, migration 00010; for requests from before it, the estimate).
  - **Why:** on 11 Nov a one-item comment request was estimated at $0.00041 and cost $0.000113. 26,000 in flight counted for about $10.7 of the comment route's $30 while they would cost about $3, and the route stopped sending for hours. Before that, assuming the prompt always cached (at 3 bytes a token), the estimate ran about 6 times low for 1–2 item requests, and the day passed the cap by what was in flight ($12.84 against $10).
  - **A round over the cap** gives the group that didn't fit and every group not built yet back in one release (`analysis: batch round held by the budget`, `sb_analysis_budget_held_items_total{route}`). A route whose day is already spent doesn't claim at all (`analysis: batch round skipped: the budget is spent for today`).
  - **To see it:** `sb-analysis stats` prints today's spend per route as the budget counts it, against the caps: answered, the requests in flight at their estimate and at their worst case, and the **worst case** of the route and the day (real cost plus every request in flight missing the cache: the most the day can come to with output as measured). It also prints what new requests are priced at: output per item and the share of the prompt read from the cache, or the defaults.
  - **Output above the measure isn't bounded:** an answer can run to `max_tokens` (16,000). The measure follows it within the day.
- **At the cap:** paid work pauses (items wait); urgent real-time items continue only if `analysis.budget.urgent_exempt` (off in production). The topic and entity curation wait too.
- **The money over the day** (the master, 25 Dec; `analysis.budget.spread`, off by default). Without it, a day's money was spent within about half an hour after midnight on what waited then. What was published during the day waited for the next day, urgent items too.
  - **On** (`enabled: true`): each hour of the Iraq day opens a 24th of the caps of comments, posts, images, videos and embeddings. What an hour leaves is there for the next. The keyword and curation jobs keep their whole line, and the day's cap stays a hard stop.
  - **Who goes first in an hour:** urgent items, then new ones, then the comment sample, then history.
    - `urgent_share` (0.1) of the open comment and post money is for urgent items only, and a batch round leaves what the urgent items waiting will cost.
    - The sample may use `comments.sample_budget_share` and history `history.budget_share` of what has opened so far, not of the whole day. The rest stays for new items later in the day.
  - **Late in the day** (`late_from`, 22 h after midnight): nothing is held back for later any more, so history gets what new items left. New posts and comments may also go past their own cap, with what other routes haven't used of the day so far. An hour later images, videos, the sample and history may too. Embeddings never may: their queue doesn't get empty.
  - **Pictures and videos** held by the budget come back when the next hour opens, those whose faces are already known too (without this setting: after 2 hours). So the hour's money goes to the newest files of all.
  - **A round claims what the open money pays for** at the measured cost of an item, and a quarter more, instead of `batch.max_items`. Batch prices stay. Smaller batches could read less of the prompt from the cache: watch the cache share in `sb-analysis stats`.
  - **Turn it on before midnight.** On a day whose caps are already spent, nothing more is sent until the hours opened have caught up with the spend.
  - **To see it:** a route with this hour's part spent logs `analysis: batch round skipped: the budget is spent for today, or for this hour`. `sb_analysis_budget_paused` is 1 only when the day's money is spent, not an hour's.
- **To look:** `sb_analysis_spent_today_usd`, `sb_analysis_cost_usd_total` by model and route, or `make analysis-status`.
- **To change:** set the budget in the config and restart the analysis containers. A new day starts at 00:00 Iraq time.

Keep the price table in `configs/default.yaml` current when providers change prices.

## Outbox

Results (`analysis.result.v1`, `analysis.media.v1`) and media acks (`fb.media.processed.v1`, `content.media.processed.v1`) leave through `analysis.outbox`, published by the relay role.
- A growing `sb_analysis_outbox_backlog` means the relay is down or cannot produce.
- **A record Kafka refuses** (its topic not writable by the Kafka user, for example) waits and is tried again: after 5 s, then twice as long each time, at most every 10 minutes. The records behind it keep flowing, and nothing is dropped.
  - `sb_analysis_publish_failed_total{topic}` and `sb_analysis_outbox_held` show it, the `AnalysisPublishRefused` alert fires after 30 minutes, and the relay logs `analysis: outbox relay` with the counts by topic.
  - Since 11 Nov. Before, the relay sent the oldest 500 records all or nothing, so one refused record held back everything behind it.
  - sb-analysis writes `analysis.*` and `content.media.processed.v1` (the media acks, as consumer `sb-analysis`): its Kafka user needs write on both.
- Acks wait in the outbox too, so a long outage can push media past its TTL.
- Records are delivered at least once: consumers deduplicate on `event_id`.
- **Versions and a restore of our database:** consumers keep a key's highest version. Every version we publish is one more than the key's last, and at least the time in minutes since 1970 (`analysis.next_version`, migration 00059; `nextVersion` in Go), so what goes out after a restore from a backup beats what was sent before it. A new topic with a version uses the same rule. A key that hasn't changed since the backup isn't sent again.

## Embeddings

*The older way, from texts the AI has read into PostgreSQL. OpenAI's part of it is off since 27 Dec 2026; [vectors for every text](#vectors-for-every-text) take its place.*

Since 20 Dec 2026 (D-086): analysed posts and comments become vectors made by a local model on the cluster's CPUs. The model is BAAI/bge-m3, served by Hugging Face's text-embeddings-inference, the chart's `embed` component. There is no outside vendor and no bill.
- **On:** `embed.enabled: true` in the chart starts the server (one pod, a 10 GiB volume for the model). It turns on `analysis.embed`, sets its url, and adds the `embed` role to the component that runs the pipeline.
- **Database:** the vectors need **pgvector** in the analysis database: a superuser runs `CREATE EXTENSION vector` once (pgvector 0.7 or later, for `halfvec`). The role makes `analysis.embeddings` (`halfvec(1024)` keyed by `content_id`, with an HNSW index for cosine distance) and the agent view `agent.item_embeddings` at start. Without pgvector it logs `analysis: embeddings not set up; the embed role waits` every 10 minutes, and the pod's other roles carry on.
- **Flow:** storing an item's analysis queues it in `analysis.embed_queue`; an edit, analysed again, queues it again. The role takes `analysis.embed.batch` items at a time and stores their vectors. An item with no text left is dropped with its vector. A failed request puts the batch back for a minute.
- **New before old** (since 26 Dec): items that were read as [history](#history) are marked `old` in the queue. New items go first, the longest waiting first; then old ones, the newest published first.
- **Without old items** (`analysis.embed.skip_old: true`, off by default): old items get no vector for now.
  - **They stay in the queue, marked**, so nothing has to be found again: `SELECT count(*) FROM analysis.embed_queue WHERE old`. `sb-analysis stats` and `sb_analysis_embed_old` count them; `sb_analysis_embed_pending` leaves them out.
  - **To embed them later:** set it to `false` and restart. They go behind the new ones, within `daily_usd`.
  - An old item whose text changes is embedded with the new ones, so no vector of an earlier text stays.
- **Watch:**
  - `sb_analysis_embed_pending` should stay small. It grows if the server can't keep up: give it more CPU, or a second server.
  - `sb_analysis_embeddings_total{outcome}`: embedded, empty, failed.
  - `sb_analysis_embed_request_seconds`, per batch.
- **Sizing (to measure on the server):** about 2.3 GB of weights, about 3–4 GB in use; requests 4 CPU and 5 GiB. Storage is about 2 KB a vector plus the index, about 5 GB per million items. To time it on the server:
  - Forward the server's port (`kubectl port-forward svc/<release>-embed 8080:80`), then time one batch of 32 short texts: `python3 -c 'import json;print(json.dumps({"inputs":["نص قصير من منشور في بغداد"]*32}))' > batch.json && time curl -s -o /dev/null -H 'content-type: application/json' --data @batch.json localhost:8080/embed`.
- **For an agent:** `SELECT content_id FROM agent.item_embeddings ORDER BY embedding <=> (SELECT embedding FROM agent.item_embeddings WHERE content_id = $1) LIMIT 10` gives the items closest to one item, among those the client may read.
- **Another model:** a model of another vector length needs a new table (the role refuses to mix lengths). `analysis.embed.dims` must match the model.

### Embeddings from OpenAI (D-094)

Since the owner's D-094 (20 Dec 2026), the vectors can come from OpenAI's embeddings API instead of the own server: `text-embedding-3-large`, asked for 1024 values so the table stays `halfvec(1024)`. The bge-m3 server never ran in production, so the table starts empty.
- **On:** in the chart, leave `embed.enabled` off (both at once is refused) and set:
  - `config.analysis.embed`: `enabled: true`, `provider: openai`, `model: text-embedding-3-large`, `dims: 1024`, `daily_usd: 3`;
  - `providerSecrets: [{provider: openai, secret: openai-provider, key: API_KEY}]`. The key reaches the pods as `SB_ANALYSIS_ANALYSIS__PROVIDERS__OPENAI__API_KEY`, from the Secret the platform's bootstrap writes. It is never in git or in a log.
  - The chart adds the `embed` role to the component that runs the pipeline. The pods reach `api.openai.com` (`analysis.providers.openai.base_url`).
- **Without the key** (the Secret not written yet): the pods start, and the embed role logs `analysis: embeddings off, the provider has no key` once and stays idle. Restart the pipeline's Deployment after the Secret is written.
- **Another model's vectors:** the role refuses a table that already holds vectors from another model (`analysis: embeddings not set up; the embed role waits ... another model`), rather than mix two models' vectors. Nothing is deleted; the owner decides what happens to the old vectors.
- **What is sent:** the item's text, as `analysis.privacy` allows (D-094: names, phone numbers and e-mails are not masked, as for the analysis prompts). Cut to `analysis.embed.max_chars`, `analysis.embed.batch` texts a request.
- **Cost:** $0.13 per million tokens (OpenAI's model page, checked 20 Dec 2026). About 16M tokens a day is about $2 a day. Each request is logged in `analysis.provider_requests` on the route `embed`, with its tokens and cost, so it counts in the day's total and in `sb-analysis stats`.
- **Budget:** its own line, `analysis.embed.daily_usd` (3), inside `analysis.budget.daily_usd`. When the line or the day's total is reached, batches wait in the queue: the role logs `analysis: embeddings wait, budget reached` at most every 10 minutes and checks again after 10 minutes. Nothing is lost; the queue (`sb_analysis_embed_pending`) grows until the next day.
- **Watch:** `sb_analysis_embeddings_total{outcome="deferred"}` (waiting for budget) and `{outcome="failed"}` (an error from the API, logged as `analysis: embed` with its status and its short code, such as `insufficient_quota`; the batch goes back for a minute). Tokens and cost also show in `sb_analysis_tokens_total{route="embed"}` and `sb_analysis_cost_usd_total{route="embed"}`.
- **Off:** `config.analysis.embed.enabled: false`. The queue and the vectors stay.
- **Erasure (D-098):** an erased account's items keep their vectors (their text stays), under its replacement ID. A collector's redaction keeps the item's vector too (its text stays).

## Vectors for every text

The role `vectors` (off by default) makes a vector for every text in the platform's ClickHouse: posts, comments, and what the AI read, saw and heard in pictures and videos. The model is Qwen3-Embedding-8B at DeepInfra (the owner's D-156, 27 Dec 2026). **Every text goes to that company,** without account names and IDs; a text itself can name people. Why and how: [`text-vectors.md`](../design/text-vectors.md).

- **It needs,** before it is switched on:
  - in ClickHouse the hash columns (`comments.text_hash`, `posts.full_text` and `posts.text_hash`, `media_analysis.text_in_image_hash`, `description_hash` and `transcript_hash`) and the tables `text_vectors_1024` and `text_vectors_512`;
  - the topic `analysis.text_vectors.v1` (3 days, not compacted), our write permission on it, and the writer that fills the two tables. **The writer must run first:** the job sees in the tables what is made already, so without it texts are paid again after a restart;
  - a login of its own to ClickHouse (only SELECT on `posts`, `comments`, `media_analysis` and the two tables; 2 threads, 2 GB, 120 seconds, 2 billion rows an hour) in a Secret with `CLICKHOUSE_HOST`, `_PORT`, `_SECURE`, `_DATABASE`, `_USER` and `_PASSWORD`;
  - DeepInfra's key in its Secret, and a way out to api.deepinfra.com, ClickHouse, Kafka and PostgreSQL.
- **On, first with pictures and videos only:**

  ```yaml
  components:
    vectors:
      enabled: true
      clickhouseSecret: <the login's Secret>
  providerSecrets:
    - {provider: deepinfra, secret: deepinfra-provider}
  config:
    analysis:
      vectors: {posts: false, comments: false}
  ```

  The component turns `analysis.vectors.enabled` on by itself. Then `posts: true`, then `comments: true`. What is newly switched on starts with the texts written from then on, and the older ones after them.
- **What it may cost:** `daily_usd` (3), beside the AI's `budget.daily_usd` and not part of it. The plan: 3 for the first hours, 10 until everything older is done (about $10 in all), then 1.5. At the limit it stops until midnight Iraq time; older texts stop at 85 % of it, so that new ones go on.
- **What to look at:**
  - `sb_analysis_vectors_late_seconds`: how long the oldest new texts have waited. Up to about 15 minutes are normal; above 3 hours the alert AnalysisVectorsLate fires.
  - `sb_analysis_vectors_texts_total` by `source` and `outcome`: `made`; `there` (ClickHouse had it); `no_words` (fewer than two letters); `refused` (by the model).
  - `sb_analysis_vectors_older_done` by `source`: 1 once everything older has its vector.
  - `sb_analysis_vectors_spent_today_usd`, `sb_analysis_vectors_request_seconds`, and `sb_analysis_vectors_requests_total` by `outcome` (`again`: tried once more).
  - The log line "analysis: vectors made" after each run of about five minutes. No text and no ID is logged.
- **It stopped or is late:**
  - "the provider has no key": the Secret is missing. Write it and restart the pod.
  - "no more vectors today": the day's money is used up. It goes on after midnight; raise `daily_usd` if new texts wait.
  - An error with a status (401, 402, 429, 5xx) is DeepInfra's: a wrong key, no money on the account, too many requests, or it is down. The job tries again by itself, at first after a minute, at most every 15 minutes. If there are many 429, lower `at_once` (64).
  - An error that names a table or a column: something is missing in ClickHouse, or the login may not read it.
  - "the model refuses too many texts": more than 20 and more than 1 % of a run. Something about the requests is wrong, so it stops rather than leave texts out.
  - "context deadline exceeded" and many `again`: answers don't come within a minute. Each request has a connection of its own, so one that hangs holds up nothing else. (Up to `a9f07c0` they shared one, and it hung for 15 minutes on 27 Dec.) Then DeepInfra is slow; the job goes on by itself. A request that ran into the limit counts at its estimated price, because it may be on the bill.
  - After a pause it catches up by itself, an hour of new texts at a time, before it goes on with older ones.
- **More room in ClickHouse:** `rows_per_hour` (1.5 billion) must stay below the login's own limit.
- **Off:** `components.vectors.enabled: false`. Nothing is lost: it goes on where it stopped.
- **Another model or another length** makes all vectors new: change `model` and `name` together (and `dims`), and tell the platform first. Two models' vectors can't be compared.

### Vectors: the checks that chose the model

The checks ran on 27 Dec 2026: BGE-M3 on our own server against OpenAI's model, then three more of our own, then Qwen3-Embedding-8B at DeepInfra, which the owner chose ([figures](../design/text-vectors.md#the-model-chosen-with-our-own-texts)). The tools stay for a later model: the server's image, the check, and a measurement of the speed alone. Nothing live uses them.

- **The server's image:** `deploy/docker/Dockerfile --target analysis-embed`. The build downloads 2.3 GB from Hugging Face, needs about 6.5 GB of memory for a minute, and stops unless the 8-bit file it makes is the one that was measured (SHA-256). The model is inside the image, so a start downloads nothing. It sets `ORT_DISABLE_TELEMETRY=1`: without it, onnxruntime sends usage events to Microsoft.
- **The check:** the chart's `vectorsCheck` (off), a Job that runs `sb-analysis vectors check` with that server beside it. It ends by itself.
  - **To run it:** `vectorsCheck.enabled: true`, `run` a new value for each run, `image.repository` (and `image.tag`) the platform's build. The OpenAI key comes from `providerSecrets`, as for the embed role, which may be off.
  - **It costs** about $0.30 by estimate. It stops before `--max-usd` (0.5). It counts in the day's total, and ends unpaid with "the day's budget has no room" when too little of it is left: then a new `run` later. Each request is in `analysis.provider_requests` on the route `embed`.
  - **It takes** about 10 to 15 minutes at the speed measured here. Its server may use 4 CPUs and 2 GiB, but requests little, so collecting goes first.
  - **Our server is asked first.** If it doesn't answer, nothing is paid. A run that fails isn't repeated by itself.
  - **It prints counts only,** no text and no ID: the texts in each set, our server's texts a second by length, and for each set, at 1,024 and at 512 values, how often the right text comes first and in the first 10 with each model.
  - **How to read it:** the last column says by how many points our model puts the right text first more often (minus: less often), with the range that could have with other texts. A range that includes 0 shows no difference. Look at the text in a picture and at the halves first; comments often say nothing about their post, so both models find few of them.
- **Another outside model** (since 27 Dec; so Qwen3-Embedding-8B at DeepInfra was checked): any OpenAI-compatible service in `analysis.providers`, in place of OpenAI. **It sends about 9,000 of our own texts to that company,** so it runs only once the owner has opened the account and saved the key.

  ```yaml
  config:
    analysis:
      providers:
        deepinfra: {kind: openai_compat, base_url: "https://api.deepinfra.com/v1/openai"}
      pricing:
        Qwen/Qwen3-Embedding-8B: {input: 0.01}
  providerSecrets:
    - {provider: deepinfra, secret: deepinfra-provider}
  vectorsCheck:
    enabled: true
    run: "3"
    args:
      - "--provider"
      - "deepinfra"
      - "--model"
      - "Qwen/Qwen3-Embedding-8B"
      - "--query-prefix"
      - "Instruct: Given a web search query, retrieve relevant passages that answer the query\nQuery:"
      - "--at-once"
      - "32"
      - "--values"
      - "1024,768,512,256"
      - "--max-usd"
      - "0.1"
  ```

  - **`--query-prefix`** goes in front of searches only; the texts to be found go as they are. Keep the double quotes: in them `\n` is a line break.
  - **`--at-once`** is how many requests run side by side (1 by default), **`--batch`** how many texts are in each (128).
  - **The log adds** for short and for longer texts: texts and tokens a second, requests refused as too many (429), requests that failed otherwise, and the middle and the longest time of an answer. Then the length of its vectors (1.0 when they come normalised) and whether it also gives them as bytes (base64), which is much less to download.
  - **It asks for the largest of `--values`** and makes the shorter ones from that answer. A vector of another length ends the run at once, and so does a wrong key (401) or a refused request (422).
  - **An error shows** its status and, at most, a known short code. Some services repeat the texts they were sent in their error, so nothing else of it is logged. This holds for OpenAI too.
- **The speed alone** (`vectorsCheck.speedOnly: true`, with a new `run` and an image of the target `analysis-embed` built from the same commit as the service): `sb-analysis vectors speed` sends up to 3,000 stored comments and 1,000 posts to our own server and prints how many it took in a second. No outside model, no key, no cost, a few minutes.
  - **Other thread counts:** `vectorsCheck.server.threads` and `vectorsCheck.server.resources.limits.cpu` go together (`8` and `"8"`). The memory limit of 3 GiB is enough for both.
  - **Clear `args`** if they are still those of the check. Its own are `--texts` and `--batch` (texts a request, 512; at most 1,024).
- **Other models** (`vectorsCheck.others`, with `oursOnly: true`): each gets a server of its own in the Job's pod and the same texts as BGE-M3, which the others are compared with. No outside model, no key, no cost.
  - **For each model:** a name and its files, each with its https address and SHA-256: `model.onnx` (the full one; with `model.onnx_data` if it has one) and `tokenizer.json`. The Job checks them and puts the model in 8 bits itself. Don't take a ready-made 8-bit file: it can be many times slower ([figures](../design/text-vectors.md#another-model)).
  - **What the model's page says goes into `env`:** `EMBED_POOLING` (`cls`, `mean` or `last`; leave it out if the file gives a `sentence_embedding`), `EMBED_PREFIX` for stored texts, `EMBED_QUERY_PREFIX` for searches, `EMBED_PAD_ID` (the tokenizer's number for `<pad>`).
  - **Lengths:** `args: ["--values", "1024,768,512,256"]`. A model with fewer values is shown at its full length in the first group.
  - **It needs** a way out to huggingface.co (and the host it sends large files from), up to 16 GiB of disk while it runs, up to 8 GiB of memory while a model is packed (3.2 for EmbeddingGemma 2), and then 1 to 2 GiB for each server. The servers work one after another.
  - **The three to compare** (the platform's choice of 27 Dec; [figures](../design/text-vectors.md#another-model)): EmbeddingGemma 2, Arctic L v2 (Snowflake, Apache 2.0) and Harrier 270M (Microsoft, MIT; 640 values):

    ```yaml
    - name: embeddinggemma-2-int8
      files:
        model.onnx:
          url: https://huggingface.co/onnx-community/embeddinggemma-2-ONNX/resolve/daa72c51243991dfcaf9f9137d2c573d8f7790c0/onnx/model.onnx
          sha256: bc47de15f81208a5c99e5ab10f746d5e33b51ea228b7dc0bef9c133a94f1c1c3
        model.onnx_data:
          url: https://huggingface.co/onnx-community/embeddinggemma-2-ONNX/resolve/daa72c51243991dfcaf9f9137d2c573d8f7790c0/onnx/model.onnx_data
          sha256: 9fd452bfc6916e5a92f080f8dada35598ca4512b21c65897d4c5974d5f9630a2
        tokenizer.json:
          url: https://huggingface.co/onnx-community/embeddinggemma-2-ONNX/resolve/daa72c51243991dfcaf9f9137d2c573d8f7790c0/tokenizer.json
          sha256: 4d777ef5bdc1aa36227abdfb77c3e49e7b9c892d16e1b6bda41c393504828be4
      env:
        EMBED_PAD_ID: "0"
        EMBED_PREFIX: "title: none | text: "
        EMBED_QUERY_PREFIX: "task: search result | query: "
    - name: arctic-l-v2-int8
      files:
        model.onnx:
          url: https://huggingface.co/Snowflake/snowflake-arctic-embed-l-v2.0/resolve/ac6544c8a46e00af67e330e85a9028c66b8cfd9a/onnx/model.onnx
          sha256: f74aa79745ccfb1e75daa7e8e6552a78402d4de193eb8ca67a931358d3e0a25e
        model.onnx_data:
          url: https://huggingface.co/Snowflake/snowflake-arctic-embed-l-v2.0/resolve/ac6544c8a46e00af67e330e85a9028c66b8cfd9a/onnx/model.onnx_data
          sha256: fe7d75ff258fbda10a6bea63c5422df5579d625355b1aca69ba6923c0ba604a9
        tokenizer.json:
          url: https://huggingface.co/Snowflake/snowflake-arctic-embed-l-v2.0/resolve/ac6544c8a46e00af67e330e85a9028c66b8cfd9a/tokenizer.json
          sha256: 39feb9863a378165ab9c5c689047203d789422966c0c58721c5309fd039a8edc
      env:
        EMBED_POOLING: "cls"
        EMBED_QUERY_PREFIX: "query: "
    - name: harrier-270m-int8
      files:
        model.onnx:
          url: https://huggingface.co/onnx-community/harrier-oss-v1-270m-ONNX/resolve/d59c919d0159aea2c19ed7d04288fcdd048d0f9c/onnx/model.onnx
          sha256: d5bff170c042556850e4941617bd45e05e7f2dd0868dc9e2beef05b8c5b62d06
        model.onnx_data:
          url: https://huggingface.co/onnx-community/harrier-oss-v1-270m-ONNX/resolve/d59c919d0159aea2c19ed7d04288fcdd048d0f9c/onnx/model.onnx_data
          sha256: f27e5e94060e994a9d79be8be9910fc2513e0f9939d934103489a2156b0ff9a8
        tokenizer.json:
          url: https://huggingface.co/onnx-community/harrier-oss-v1-270m-ONNX/resolve/d59c919d0159aea2c19ed7d04288fcdd048d0f9c/tokenizer.json
          sha256: ec95be298bea26f90370854faa650744c9fb0a04ca5e5ff95dd3913393ac5e45
      env:
        EMBED_PAD_ID: "0"
        EMBED_QUERY_PREFIX: "Instruct: Given a web search query, retrieve relevant passages that answer the query\nQuery: "
    ```
- **Back to off:** set `vectorsCheck.enabled: false` once the log is read. The finished Job stays (it isn't pruned).

## Faces (REQ-028)

The owner's D-095: every face is checked, linked to a known person or grouped as "Unknown person #N". Design: [`face-recognition-plan.md`](../master/face-recognition-plan.md).
- **F1 (built):** the face server, its client, the settings and a benchmark.
- **F2a (built):** the media worker sends the server every image it analyses and keeps the faces found (below, "Faces kept").
- **F2b (built):** videos too: their frames go to the server, and each video keeps the best face of each person it shows, with the frame's time (below, "Videos").
- **F2c (built):** commenters' profile pictures get the face check only, with no vision description (the owner's D-097).
- **F3a (built):** every face kept gets its unknown group ("Unknown person #N"), and a possible match when it looks like a known person (below, "Groups and possible matches"). Nothing is decided without a person.
- **F3b part 1 (built):** the actions that decide them, kept with who took them, and undo (below, "Face actions").
- **F3b part 2 (built):** `faces calibrate`, the error rates of the thresholds on our own labelled faces (below, "Calibration").
- **Another model (built, a test, off):** `faces compare`, face models side by side on our stored crops (below, "Another face model").
- **F3b part 3 (built):** an entity's user's links wait for our team to confirm them before they count beyond that entity (the master, 20 Dec; below, "Entity links").
- **To come:** F4, publishing (contracts v1.9.0).
- **The server:** the chart's `faces` component, built from this repository (`deploy/docker/Dockerfile --target analysis-faces`; the platform builds it and sets `faces.image`). Python with OpenCV 4.12:
  - YuNet (`face_detection_yunet_2023mar`, MIT) finds the faces;
  - SFace (`face_recognition_sface_2021dec`, Apache 2.0) turns each into 128 numbers.
  
  Both models are inside the image, pinned to a commit and a SHA-256, so it needs no volume and no download at start. It runs on CPU: one replica requests 1 CPU and 1 GiB. It keeps nothing and logs nothing about an image.
- **On:** `faces.enabled: true` starts the server and turns `analysis.faces` on with its url (`http://<release>-faces:80`), and the bucket from `platform-credentials`' `S3_BUCKET_FACES` (below). More throughput: `faces.replicas`, or `faces.workers` with more CPU. Production, first 9 minutes (25 Dec): about 7 pictures a second with one worker, which used about 1.1 CPU.
- **API:** `POST /v1/faces` with an image's bytes (JPEG, PNG, WebP, BMP or TIFF; up to 32 MiB and 40 million pixels). `GET /healthz` gives the models.
  - Faces are looked for on a copy whose long side is `detect_max_side` (1280) pixels. Boxes, crops and vectors use the full image.
  - For each kept face: its box and 5 landmarks in the image's pixels, the detector's score, yaw and roll, sharpness, its vector (L2-normalised, so cosine similarity is a dot product), and its crop (112×112 JPEG, aligned as ArcFace expects, so a later model can re-embed the crops).
  - The answer also counts the faces found but not kept.
- **What is kept** (`analysis.faces`, sent with every request, so changes need no new image):
  - `min_face_px` (40): a face's short side at full size;
  - `min_score` (0.8): the detector's confidence;
  - `max_yaw` (0.45): 0 facing the camera, about 0.5 in profile;
  - `min_sharpness` (0, off until real faces are measured): the variance of the Laplacian of the crop;
  - `max_faces` (30): per image, the largest first.
  
  The others are counted as `small`, `turned`, `over_limit` or `blurred`.
- **Commands:** they need only the server, not the database or Kafka.
  - `sb-analysis faces health [--url U]` checks the server.
  - `sb-analysis faces bench --dir D [--url U] [--repeat 3] [--concurrency 1]` sends a directory's images and prints, for the whole run:
    - images per second, and milliseconds per image (p50, p95, max);
    - the server's own decode, detect, and align-and-embed times;
    - faces found and kept per image, and the skipped counts;
    - the kept faces' size, score, yaw, sharpness and quality (p10, p50, p90).
    
    It prints no file names and nothing about a face. To time it on the cluster:
    1. Forward the server's port (`kubectl port-forward svc/<release>-faces 8080:80`).
    2. Run the bench against a folder of sample images on your own machine: `sb-analysis faces bench --url http://localhost:8080 --dir ./sample --repeat 5`.
    
    Keep the images off the repository.
- **Faces kept (F2a, F2b).** With faces on, the media worker sends every image it analyses to the server: post images, comment images, covers, monitored accounts' profile pictures and banners, YouTube thumbnails (at full size). Videos' frames go too (below). Commenters' profile pictures get the face check only (D-097): no vision call, and they are acknowledged `SKIPPED` (`policy:not_monitored`) as before. GIFs and stickers are still skipped.
  - **Commenters' pictures, a daily cap:** at most `analysis.faces.avatar_daily_cap` (200,000) are sent a day (Iraq time), all media pods together (`analysis.face_avatar_days`). A picture looked at before (a default avatar, say) uses none of it. Over the cap, a picture waits for the next day without losing a try; 6 hours before its deadline (`analysis.media.video.frames_only_within`) it is acknowledged without its faces (`sb_analysis_face_avatars_total{outcome="dropped"}`), and its collector deletes the file. **So the cap only delays them while fewer come than it lets through in the 72 hours a file has:** with 400,000 a day, more than about 1.2 million in three days are lost for the faces (nothing else is). 0 stops commenters' pictures being checked. The first backlog (about a million, the master says) takes about five days at the cap.
  - **Whose pictures go first** (the owner, 26 Dec: regular commenters first): `analysis.faces.avatar_first`, off by default.
    - **First, even over the cap:** an account in whose own picture our team named a person (or that a person was made from), and an account in a client's list (the portal's, applied or only counted, or ours).
    - **Then, within the cap:** an account with no comment here, as it may be a new page; and a commenter with at least `comments` (3) comments, read or held, or on at least `pages` (2) pages.
    - **The others** fill the cap evenly over the day: at noon they are checked only while less than half of it is used, so what the first take ahead of that comes off the others'. Without room, one is looked at again after a day (it may have commented more by then), and 6 hours before its deadline it is left out.
    - **To switch it on:** `enabled: true` alone looks each commenter up and counts, and changes nothing. After a few hours, read `sb_analysis_face_avatar_people_total{group,comments,pages}`: each picture once, when its turn is decided. `group` is `named`, `followed`, `unknown` (no comment here), `often` or `other`. If `often` alone comes near the cap in a day, raise `comments`. Then `apply: true`.
    - **What it leaves out:** `sb_analysis_face_avatars_total{outcome="left_out"}`; `later` is one that waits, counted at each look. `dropped` and `capped` then count only those that go first.
    - **Back:** `apply: false`. Those waiting are looked at within a day and then follow the plain cap. The ones left out are gone until the person changes the picture.
    - **How many give a face:** `sb_analysis_face_avatar_faces_total{face}` (`kept`, `none`), whether the choice is on or not.
  - **The bucket:** `analysis.faces.bucket`, which the chart reads from `S3_BUCKET_FACES` in `platform-credentials` (the master: `securebrand-prod-faces`, no expiry, in the nightly copy to B2). analysis's S3 key must read and write it. The key is optional in the chart: without it, or with the bucket missing, the pods start and the media role logs `analysis: faces off, ...` and analyses as before. A restart picks the bucket up. **Commenters' pictures wait meanwhile** (since 25 Dec; `sb_analysis_face_avatars_total{outcome="held"}`), until near their deadline: acknowledged, their collector deletes them, unchecked.
  - **Postgres:** the media role makes `analysis.faces` at start. Its vectors need pgvector, already there for the embeddings. Without it the role logs `faces off` and goes on without faces.
  - **What is stored**, per file (its SHA-256):
    - `analysis.face_files`: the image size (a video's frames, as taken), the models, the pictures looked at (`frames`: 1 for an image), and faces found, kept and skipped (too small, turned, over the limit, blurred, or a video's `duplicate`). A file the server can't read is kept as `unreadable`, so it isn't sent again.
    - `analysis.faces`: per kept face, its box, landmarks, score, yaw, roll, sharpness, quality, vector (`halfvec(128)`) and crop key; for a video, `frame_ms`, the frame's time (empty for an image).
    - `analysis.face_media`: every media item that carries the file, with its source and owning item.
    - The crops in the bucket, as `<sha256>/<n>.jpg` for an image and `<sha256>/f<frame>-<n>.jpg` for a video (about 5 KB each).
    
    Nothing face-related is published or shown in the agent views yet (F4).
  - **Videos (F2b).** The worker already takes up to `media.video.max_frames` (8) evenly spaced frames from a video for its vision call. With faces on it takes them at `analysis.faces.frame_side` (1024) pixels on the long side, but no larger than the video itself, sends each to the face server, and shrinks them to `media.video.frame_side` (512) for the vision call. ffmpeg still runs once, and the vision call's cost doesn't change.
    - **The best face of each person** (the master, 20 Dec): two faces of one video are the same person when their similarity is `analysis.faces.video_same` (0.6) or more. Of each person, the face with the best quality is kept with its frame's time; the others are counted as `duplicate`. `analysis.faces.video_dedupe: false` keeps every frame's faces instead. 0.6 is a first guess, to be set by the calibration in F3.
    - Boxes and landmarks are in the frame's pixels (`face_files.width` and `height`), not the video's.
    - A frame the server can't read or refuses is passed over. A video none of whose frames it reads is kept as `unreadable`.
    - While the vision budget is spent, a video is fetched once and its frames taken (without the audio) for its faces alone.
  - **Duplicates:** a file with the same SHA-256 as one looked at before is only linked, not sent again; that includes a file whose vision result is reused.
  - **Before the budget:** faces cost nothing. While the vision budget is spent, a file is fetched once for its faces and goes back to wait for the budget. When it comes back, its faces are known and it isn't sent again. **It comes back after 2 hours, not 10 minutes** (at midnight at the latest, when the budget starts again; since 25 Dec): with 300,000 files waiting, the same first ones came back before the last had their turn. So a budget raised during the day reaches the files already waiting within 2 hours.
  - **fbs's own files** (`fb.media.ready.v1`, since 25 Dec) carry their SHA-256 too, as the contract's do: an identical file's faces, and its paid analysis, are used again without fetching it. One queued before without it is known by its media ID, so it is fetched once as well.
  - **When the server fails** (unreachable, an error, or a crop not written), the file goes back to the queue for `analysis.faces.retry_after` (2 minutes) without losing a try, and before its vision call; while the budget is spent too. Within `media.video.frames_only_within` of its deadline (at least an hour), it is analysed without its faces. An image the server refuses (too large) is analysed without faces.
  - **Groups and possible matches (F3a).** The media role matches the faces kept, oldest first, `analysis.faces.match.batch` (200) every `every` (10 seconds), on one pod at a time. Each face gets:
    - **its group** (stricter since 26 Dec, below): with two of its 10 nearest faces at `join` (0.62) in one group, and at least `join_mean` (0.45) alike to all that group's faces on average, it joins that group; otherwise it starts a new one. A group of one face, or of copies of one picture, needs `join_one` (0.70). A second group that qualifies gets a merge proposal.
    - **Two faces of one picture are two people:** they never share a group, and their groups are never proposed for a merge (our team can still merge them, for a collage of one person). How often this kept a face out of a group it qualified for is counted in `sb_analysis_faces_same_picture_total`: a free measure of wrong likenesses.
    - **The lines rise with the faces stored:** `join` and `join_one` by `join_rise` (0.05) for each tenfold above 100,000 (0.67 and 0.75 at 1 million), because the strangers above a fixed line grow with the faces.
    - **Why (the owner, 26 Dec: far too many groups held several people).** Two faults. At 0.45 a face had about 70 strangers above the line among 133,538 faces (measured on 15 million random pairs). And a group's centre is close to everybody once the group holds many people, so mixed groups pulled in more: 126 groups held 30% of all faces. **The price of the stricter lines:** about half of one person's pairs of photos are below 0.62, so one person can have several groups. The owner prefers that to two people in one group: a merge is one click.
    - **Size and sharpness are no lever:** small and blurred faces had no more strangers per pair than the others, so `min_face_px` and `min_sharpness` stay as they were.
    - **Grouping the stored faces again** (`analysis.faces.match.regroup`, 0: off; since 26 Dec). The lines above hold for faces matched from now on; this takes the groups made before apart and groups their faces by today's lines.
      - **To start:** set `regroup: 1`. Each number runs once, so it can stay set; after another change of the lines, a higher number groups everything again.
      - **To put it back:** set `regroup_back: 1`. Every face goes back to the group it was in before round 1, and no round up to that number starts again.
      - **What it does:** a group of two faces or more, largest first, keeps its number and its best face (the picture people know #N by). Its other faces wait for the matcher like new ones: they join a group, #N too, or start new ones. `regroup_batch` (1,000) faces a step, a step every `every` (10 seconds) at most, and none while faces wait, so new faces are matched as before.
      - **A person's hand wins:** a group that somebody named, linked, merged, moved a face of, or decided a suggestion about stays whole; so does one with a linked face. A match our team rejected for a face isn't proposed again. Putting back leaves what a person has touched since.
      - **Regroup first, then move by hand:** a mixed group somebody has moved a few faces out of counts as worked on and stays whole, with the strangers still in it.
      - **Nothing is deleted:** no face, vector, crop or group. `analysis.face_regroups` keeps where each face was. No tombstone goes out. A group left empty by putting a round back keeps its record, with `faces` 0.
      - **Suggestions:** those about a group taken apart, and at the end the merges under `merge`, go `stale` and leave the team's list (their records go out again). At the end the groups are compared, which makes new ones. Putting back doesn't open the old ones again.
      - **What goes out:** the changed groups, the suggestions, and the media items whose faces changed group, as updated records with a higher `version`, at the publish job's pace. A media item with a waiting face keeps its last record until the face is matched.
      - **Watch:** `sb_analysis_faces_regroup_left` (falls to 0), `sb_analysis_faces_unmatched` (up to one step), `sb_analysis_face_publish_queue` (rises, then falls), and the log lines `faces grouped again`; the last one says `nothing left to do`. It goes on after a restart.
    - **Cleaning up the groups linked to a named person** (`analysis.faces.match.clean`, 0: off; since 30 Dec). Regrouping leaves a group with a person's hand on it whole. A mixed group that was named before the lines of 26 December so kept its strangers, all under that person's name.
      - **First count:** set `clean_check: true`. At each start, one log line `a named person's faces, checked only` for each named person, by their place in the order of their numbers (never a name or an ID), and nothing changes. Then `named people's faces checked, nothing changed`. Turn it off again afterwards.
      - **The line's figures:** `groups` and `faces`; `cover_in_middle`, `cover_near_it`, `cover_outside` and `no_middle` (groups; the last two are left alone, with `left_alone` faces); `stay` = `in_middle` + `near_it` + `decided_one_by_one`; `leave`, `of_them_same_picture` among them; `leaving_alike`, how alike the leaving ones are to the middle on average, as `0.10:3 0.15:20` (the lower end of each step of 0.05); `standing` faces from then on and `standing_gone` of today's; `suggestions` open about them and `suggestions_closing`.
      - **To do it:** set `clean: 1`. Each number runs once, so it can stay set. A group named after the round has ended waits for the next number.
      - **To put it back:** set `clean_back: 1`. Every face goes back to the group and the person it was with, the standing faces are chosen as before, and the suggestions the round closed open again. No round up to that number starts again.
      - **The middle** of a group: around the face with the most others at `join`, all those at `join` to it that are `join_mean` alike to one another on average. At least 3 faces.
      - **The face our team named it by** (the group's best picture when it was linked, not today's) must be in the middle, or meet the lines against it. If not, the group is left alone, as is one without a middle: the middle may be somebody else.
      - **What stays:** the middle; a face with two of the middle's at `join` and `join_mean` alike to the middle on average (today's lines, against the middle and not the whole group); and a face our team decided about by itself (linked, moved in, accepted). Of two faces of one picture only one stays.
      - **The others leave the group and the person** and wait for the matcher like new ones: they start or join other groups, and can be suggested for the person again when they are `possible` alike to one of the new standing faces.
      - **The standing faces** come from the middle only, as long as there is one. In a group left alone: the face our team saw, and those at `join` to it. They are chosen before the matcher and the suggestions run again.
      - **Suggestions:** those about a face that left, those for the person that none of the new standing faces supports, and merges of a group that lost faces go `stale`.
      - **A person's hand wins when putting back:** a face, or its new group, that somebody has decided about since stays where it is. While a round is in place, undoing the naming itself is refused where its faces have changed; put the round back first.
      - **Nothing is deleted:** `analysis.face_cleanups` keeps where each face was, `analysis.face_cleanup_rounds` which rounds ran. No tombstone goes out.
      - **What goes out:** the groups, persons and suggestions changed, and the media items of the faces that left, once those have a group again, with a higher `version`.
      - **How it runs:** one person a step, between two rounds of the matcher, after a regrouping; the suggestions' job waits until it has ended. It goes on after a restart. The last line says `nothing left to do`.
    - **A new face joins a named person's group only if it is like the person too** (since 30 Dec, always on): `join_mean` alike to their standing faces on average and `possible` to the nearest, besides the lines of the group itself. Otherwise it starts or joins another group.
    - **a possible match:** when a known person's reference face is `possible` (0.40) alike or more, a proposal waits for a person. With `auto_link: true` (off; the master: not before the calibration), from `link` (0.50) it is linked directly.
    - Every `propose_every` (6 hours) and at each start, the groups changed since are compared: a merge proposal for two groups whose centres are `merge` (0.65; before 26 Dec 0.55) alike and whose faces are `join_mean` alike on average (two groups of one face, or of copies of one picture: `join_one`), and a possible match for a group like a known person. It works in steps of 100 groups and keeps each step (since 25 Dec; before, all groups in one transaction, which kept the matcher, our team's actions and a starting media pod waiting until its end). Its end is logged: `face groups looked at for proposals`.
    - **When somebody is named or confirmed** (since 25 Dec): within about 10 seconds, each of their new reference faces is compared with the groups held already, and every group `possible` alike or more, of the 40 nearest, becomes a possible match. Before, only groups that changed after the naming were compared. Confirming one brings more: its faces are compared too. `analysis.face_compared` (migration 00060) keeps which faces were compared; undoing a naming takes its open matches away.
    - Proposals sit in `analysis.face_proposals` (open, accepted, rejected, stale) until F3b's actions decide them. Only one is open for the same pair, and what our team rejected isn't proposed again (since 25 Dec; before, it came back once the group changed). The same holds for what a person took out (since 26 Dec): a face moved out of a group, or a face or group no longer linked to a person, isn't suggested for that group or person again, also not after the group or person was merged into another. `analysis.face_taken_out` keeps it; an undone action counts for nothing. An open suggestion that a person's hand has settled goes `stale` at the next look.
    - One-face groups unseen for `single_days` (90) leave the search index, so it stays small; they are still found by their centre.
    - **Tables:** `analysis.persons`, `analysis.face_proposals` (migration 00026), and `analysis.face_groups`, made at start like `analysis.faces`, which gains each face's group, person, outcome and scores.
    - A face joining a group a person linked to someone is that person's possible match (linked with `auto_link`).
    - `possible` and `link` are first guesses (SFace's own line is 0.363): the calibration (F3b part 2) sets them, before anybody is named. The join lines were set from the counts of 26 Dec.
  - **Face actions (F3b).** A person decides, with `sb-analysis faces ...` (the portal later sends the same actions). Each takes `--by NAME` (kept with it, as our team) and `--note`, and prints its id:
    - `person-add --name N [--entity E]`; `define (--group G | --face F) --name N [--account A]` (a new person from a group or a face; with `--account`, seeded from that account in the same action, which one undo takes back); `link (--group G | --face F) --person P`; `unlink --group G`;
    - `unlink --face F --person P`: a face linked to P. If its group is linked to P too, the face leaves for a new unknown group (otherwise the group's next link would put it back); if it was linked apart from its group, it goes back to its group's person, or to none;
    - **A face given to a person leaves its group** (since 26 Dec; before, it stayed): with `link --face`, `define` of faces, `move --into-person`, or an accepted match, seed or link of a face, when its group isn't linked to that person. So a person who picks somebody's pictures out of a mixed group cleans it for the matching too: those faces no longer count in its average, and new ones like them no longer join it.
      - They go into the person's group: the largest our team linked. Without one, into one of their own groups if they are all of its faces, else into a new one. The group is linked to the person. One undo puts everything back.
      - A group with another face of the same picture is never chosen, and two chosen faces of one picture are refused: they are two people.
      - An entity's user's link moves nothing until our team confirms it.
      - The answer to the portal names no group for these (contracts v1.19.0 has that for a move without a target and an unlinked face only); the faces' and groups' own records say where they are.
    - `merge --group G --into H` (G stays, pointing to H; the kept group takes the person either was linked to; two groups linked to different people are refused);
    - `merge-persons --person P --into-person Q`: P's groups, linked faces and open proposals go to Q; P is withdrawn (kept) with `merged_into` Q. Our team only;
    - `move --face F [--from-group G | --from-person P] (--into H | --new | --into-person Q)` (a face put in a linked group takes its person; elsewhere it is no one's; to a person, see below; `--from-...` is checked); `not-a-face --face F` (out of its group and the search, never matched again);
    - `proposals [--kind merge|possible_match|seed]`, then `accept|reject --proposal X`. Accepting a merge puts the smaller group into the larger; a possible match of a face links that face, of a group links the group;
    - `seed --account A (--person P | --name N)`: a person from a monitored account; the account's profile-picture faces become `seed` proposals to confirm (score 0: from the account, not a likeness);
    - `erase-person --person P --yes-delete`: their faces, crops, links, proposals and record, as a lifecycle `person:<n>` erasure; it can't be undone, and the kept actions about them lose the name, the account they were seeded from and the notes. Everyone merged into them goes too;
    - `show (--group G | --person P)`: counts and crop keys, never a vector; `log`: the actions, newest first, with who and whether each can still be undone;
    - **undo:** `undo --action ID` puts back what the action decided, if nothing has changed those faces, groups, proposals or people since (otherwise it says which, so the later action is undone first). A suggestion whose acceptance or rejection is undone is open again, the same one; if its question was settled another way since (its group merged or linked), the undo is refused until that is undone. Undoing an undo does the action again. A person created by mistake is withdrawn, kept, not deleted.
    - **Reference faces:** a known person's best 50 linked faces by quality (per model), worked out again after every action; the matcher compares new faces with them.
    - **Who:** our admin and team act on everything. An entity's user (the portal) acts only on faces in its entity's media, undoes any action of its entity's users (the contract; the master, 20 Dec), and can't seed, merge people or erase. Deciding a face's proposal touches that face only, so they can decide it even when its group also holds other entities' faces. The CLI acts as our team.
    - **An entity's media (the master, 21 Dec).** A face is in it when one of the media carrying its file belongs to a post or a comment (replies are comments) of an account the entity monitors (`client_sources`, matched on the media's `account_id`). Media owned by an account (profile pictures, banners, the entity's own source's included), an audio (sound covers) or a playlist stay with our team. The test is the owner's kind, not the media's role: a post video's cover is a post's. `face_media.owner_kind` keeps the kind announced in `MediaReady.owner_kind`, else the owner ID's middle part (`platform:kind:id`); migration 00037 filled it that way for the media stored before, and a media whose kind isn't known counts as our team's. An action outside the entity's media is refused as out of scope (`ErrFaceOutOfScope`), and the views show an entity's user only faces in its media.
    - **Entity links (F3b part 3, the master, 20 Dec).** Known people are shared, so an entity's user's link (link, define, merge, accepting a possible match, moving a face into a linked group) counts at once in that entity's own view only, and waits for our team:
      - each such link is a `confirm_link` proposal (one per group, or per face linked apart from its group), listed by `faces proposals --kind confirm_link` with the entity that made it; only our team accepts or rejects it;
      - until accepted, its faces are no reference faces, a new face joining the group gets no possible match from it, and the calibration doesn't count it; accepted, it counts like our team's own link;
      - rejected, it stays in that entity's view, marked there "not confirmed by SecureBrand" so the entity knows our team disagrees, and never a reference face or calibration label; the rejection is kept in `analysis.face_actions` with who made it, and can be undone; our team unlinks it as a separate action if needed. A rejected link isn't proposed again;
      - what each viewer sees: our team sees everything (`faces show` marks a link not yet confirmed with its entity); an entity's user sees only faces in its own media, and another entity's unconfirmed link as no link, so a person's page shows only its own organisation's faces;
      - kept in `link_entity` and `link_rejected` on `analysis.faces` and `analysis.face_groups` (`link_entity` NULL: made or confirmed by our team), made at start with the face tables; undo restores them, and undoing the link makes its proposal stale.
    - **Kept:** `analysis.face_actions` (migration 00029; who, role, entity, targets, note, and the decisions changed, before and after, for undo). A replayed action id changes nothing. With faces off (no face tables yet), the actions refuse and say so.
  - **Calibration (F3b part 2).** `sb-analysis faces calibrate [--embedder E] [--pairs N]` measures the thresholds on faces our team has labelled through the actions. It only reads: it changes no face and no setting.
    - **Labels:** two faces linked to one known person are the same person; faces linked to two different people are different people. A face or group our team rejected as a person's possible match (or seed) is a hard case of different people: the face, or the group's cover face, is measured against that person's nearest linked face. Only links made or confirmed by our team count (part 3), and only our team's rejections. At most 40 faces per person (the best), so one person with many faces doesn't make most pairs; at most `--pairs` (5,000) of each kind, picked at random (different people's from a random sample of faces, so a large set stays quick).
    - **It prints,** for each threshold from 0.20 to 0.80 (steps of 0.025): the share of different people's pairs at or above it (they would be matched) and of the same person's pairs below it (missed), with the thresholds set now (`analysis.faces.match`: possible, link, join, join_one, merge; and `analysis.faces.video_same`) shown at their step.
    - **Recommendation,** only with at least 250 pairs of each kind (about 500 in all): `possible`, the highest threshold that still finds 95% of the same person's pairs; `link`, the lowest that matches at most 0.1% of different people's pairs. Changing them is a settings change, in a release; `auto_link` stays off until the master decides.
    - **Caveat:** the same real person added twice as two known people makes false "different" pairs. Merge such people (link one's groups to the other) before calibrating.
    - **One model at a time:** vectors of two embedders are never compared; the default is the one with the most faces.
  - **Another face model (the owner's D-133; since 26 Dec).** `sb-analysis faces compare` puts face models side by side on our own stored crops. It is a test: nothing live reads what it writes, `analysis.faces.match` and the live face server stay as they are, and the live model changes only after the owner has seen the figures.
    - **The Job:** the chart's `faceCompare` (off), with `run` a new value for each run and `image.repository` the platform's build of the target `analysis-faces-compare`. One container holds the command and the models' own server (`deploy/faces/compare.py`), limited to 1 CPU and 4 GiB. It needs `faces.enabled`. With `atOnce: 2`, 2 CPUs and 6 GiB it takes half the time.
    - **The models** (`deploy/faces/models.json`, each with its licence and source; the owner's yes to both new ones on 26 Dec):

      | Model | Licence | Values | Time a face, one core |
      |---|---|---|---|
      | SFace, today's | Apache 2.0 | 128 | 0.03 s |
      | HyperFace-50k-StyleGAN (Idiap), trained on computer-made faces | MIT | 512 | 0.16 s |
      | AuraFace v1 (fal), of its repository the recognition model only | Apache 2.0 | 512 | 0.27 s |

      Each also runs as `+mirror`: the vectors of a crop and of its mirror image added up, in twice the time. HyperFace is published as a PyTorch checkpoint. The image's build reads its numbers into an ONNX file (`deploy/faces/hyperface.py`), runs nothing from it, and stops unless the file is the very one that was compared with the published network in PyTorch.
    - **To add one:** an `ADD --checksum` line in the Dockerfile's target and an entry in the list (`kind: arcface` for an ONNX file that takes a 112x112 crop; `order: bgr` if blue comes first). No model file is in git.
    - **Before our own faces** (26 Dec): 1,000 pictures of 100 computer-made people ([Synthetic Identity Faces](https://huggingface.co/datasets/willalexm/synthetic-identity-faces), CC BY 4.0), only to see that each model is used right. AuraFace gives the very scores the set's author lists for it (they used AuraFace to sort the set, which should favour it). At 1 mistake in 1,000, today's model finds 79% of one person's pairs, HyperFace 83% (1.5 to 6.5 more), AuraFace 70%; with the mirror image 81%, 84% and 76%. Made-up faces are cleaner than ours and decide nothing: the Job on our own does.
    - **The sample:** `--faces` (20,000) at random, the same ones for the same `--sample`: two in five from pictures with several faces, the others the only face of an account's profile picture, one an account. A run that stopped goes on where it was; a finished one only measures again. Two accounts often show the same public figure, enough of them to be most of the "mistakes" at 1 in 100,000. So a pair that every model takes for one person, each at its own line for 1 mistake in 10,000, is left out for all of them. That works while one person is on fewer than about 1 in 100 of the accounts: beyond that their pairs set the lines themselves.
    - **Leaving a model out:** `--without hyperface-50k-stylegan` in the Job's `args` leaves it out with its mirror form: it is neither asked for vectors nor measured, and the vectors it has stay stored. Do that with a model that finds next to nothing. It never agrees that a pair is one person, so public figures shown by two accounts count as the other models' mistakes, their lines come out too strict, and they seem to find less than they do. The same sample measured again takes only the 10 to 15 minutes of the measuring.
    - **Which model finds more** is measured on pairs of one person, from three places, each with its own table:
      - **Pages' own pictures** (`--pages`, 600): a page's profile picture and pictures of up to four posts of different days, each with one face. No model chose them. Some show somebody else, equally often for every model, so they say which model finds more, not how much it finds.
      - **People our team named** (from 8 pictures up, 30 at most each; taken by itself, again at each start). Today's model put most of these pictures together, so another model can hardly do better here. A model that does worse here is worse.
      - **People picked by eye** (`peopleSecret`, a Secret with the key `people.txt`): a line for each person with their face numbers (`faces show` prints them), no name. They must not come from our own groups, which today's model made; best are all the pictures of one person on a page that somebody went through completely. They can be added later to the same sample.
    - **What it prints** (counts only: no name, picture or face number): for each model the milliseconds a face, and at 1 mistake in 1,000, 10,000 and 100,000 pairs of two people:
      - its line, set on one half of the faces, and the mistakes that line makes on the other half;
      - how many of one person's pairs it finds, by the size of the smaller face, and how much more than today's model. The range beside it says how far that could move with other people picked; if it includes 0, no difference is shown;
      - what today's grouping rules make of the sample with its vectors, at lines as strict as today's: the groups, the faces kept out for another face of their picture, how many groups one person is spread over, and groups that hold two of the people.
      
      "Too few pairs" stands where a share of mistakes can't be measured.
    - **Mistakes are counted twice:** on two accounts' profile pictures (nearly always two people; the figures to decide by), and on faces of one picture, which are harder but have collages of one person among them. Copies of one photo (0.9 alike) count nowhere.
    - **A check of the test itself:** "as the stored vector" says how alike today's model is on a stored crop to the vector the live server kept. It should be close to 1; if not, the other figures mean nothing.
    - **Time:** about 7 hours for 20,000 crops, the pages and all three models, each also with the mirror image, on one core; 4 with two. A stopped run goes on. The measuring at the end takes about 10 to 15 minutes on one core.
    - **The tables:** `analysis.face_compare_faces` and `analysis.face_compare_vectors`, made by the command. A face that is deleted (an erasure) takes its vectors there along. The rest stays until a reviewed change removes it.
  - **Publishing (F4, contracts v1.9.0):** the known people (`analysis.persons.v1`, key `person:<n>`), the unknown groups (`analysis.face_groups.v1`, `fg:<N>`), the proposals (`analysis.face_proposals.v1`, `prop:<n>`) and the faces of each media item (`analysis.media_faces.v1`, key: the media ID), all compacted, go out through the outbox as they change.
    - **How:** triggers on the face tables queue each changed key in `analysis.face_publish_queue`, whatever changed it (the matcher, an action, the proposals job, an erasure). The job `face-publish` runs at the matcher's pace (`analysis.faces.match.every`, one pod at a time), builds each key's record as it now stands and sends it only if it differs from the last one (`analysis.face_published` keeps each key's version and a hash). `version` grows with each change and is at least the time in minutes since 1970 (since 25 Dec; before, it counted from 1), so readers, who keep the highest, take what goes out after a restore from a backup; `event_id` is `<key>:<version>`.
    - **What they hold:** a group's `media` and `cover_face_id` count only the media published on `analysis.media_faces.v1` (below). A person carries the portal's `person_ref` when the portal defined it, and `merged_into` once merged into another person (withdrawn); undoing the merge clears both `withdrawn_at` and `merged_into` (contracts v1.11.0). A person whose naming was undone goes out with the word `withdrawn` in place of the name (since 25 Dec; the contract's check refuses an empty one); the name stays in `analysis.persons`, as the undo can be undone, and then goes out again. A merged one keeps it. A person an entity's user defined carries that entity in `defined_by_entity_id` until our team confirms one of its links. A proposal's `decided_by_action_id` is set when the portal decided it (the CLI's actions have no UUID). A seed from a fbs page names it as `fb:account:<id>`.
    - **Proposals wait until they can be judged** (the master, 20 Dec): a proposal goes out only once its face, or every face of its groups, is in a published media item, so the team's queue in the portal never shows something it can't look at. A new media item of a file queues the open proposals about its faces; one decided or stale before then is never sent.
    - **Media items** (part 2): those announced through the contract (`content.media.ready.v1`), and fbs's own (`fb.media.ready.v1`) with `analysis.media.facebook_results.publish` on (since 25 Dec, below), once their file was checked: a file without faces at once; one with faces once the matcher has placed every face (a few seconds, at `analysis.faces.match.every`). An unreadable file has no record. Each face carries its box as fractions of the picture, its group, how alike it is to the group's other faces on average (`group_score`, contracts v1.19.0; 0 when alone; worked out when the record goes out, and not sent again only because the group grew), its match, and its own `person_id` only when it is linked apart from its group (readers take the group's person otherwise); a video's faces carry their frame among the frames checked. Faces marked "not a face" leave the list and are counted in `skipped.not_face`. A media item goes again when one of its faces changes, including when its group is linked, merged or unlinked (the contract asks only for a face's own changes; these few extra records are harmless), and when its job's account or owner changes (an erasure's replacement ID).
    - **fbs's own files:** the same files as for its results (posts, comments and followed accounts' own pictures, never a commenter's own), under the same IDs (`fb:media:<uuid>`). `face_media.fb_result` keeps what became of each. `facebook_results.publish_stored` queues those found before, `stored_batch` a minute; `sb_analysis_facebook_media_results_waiting{kind="faces"}` shows how many are left. Turned off again, what went out is kept up to date and nothing new goes.
    - **Erased:** a person's erasure sends a tombstone for the person, and for their proposals (deleted with them). An account's erasure sends a tombstone for each of its profile pictures and banners (their jobs go), and its other media again under the replacement ID.
    - **Each tombstone goes out twice** (since 25 Dec), the second 90 minutes after the first (`analysis.face_published.again_at`, so a restart doesn't lose it), unless the key has a record again by then. Kafka's compaction never touches the newest file of a partition, and starts a new one only when a record is written `segment.ms` (an hour on these topics) after the file's first. On a quiet topic such as `analysis.persons.v1`, one tombstone would leave the record before it, with the name, readable until something else is published. Measured on Kafka 4.4.0: after one tombstone the name was still readable, after the second it was gone. If Kafka couldn't be written to for that whole time, both go out together, and the name stays until the next record on that partition.
  - **The portal's face actions (F5, `portal.face_actions.v1`, contracts v1.9.0; `Person.person_ref` and `merged_into`, v1.11.0).** What a person does on faces in the portal or the staff console, applied with the same rules as the CLI's actions above.
    - **Off by default:** `analysis.faces.actions.enabled` (consumer group `analysis.faces.actions.consumer_group`, default `analysis-face-actions`). Every action shape is built, and the platform has made the topic, with read access for analysis on it and on every group (platform #265); it stays off until the master turns it on (with faces on in the media role). With faces on, the media role reads the topic from the start in its own group, and commits only what it has applied. `false` stops reading; what was applied stays.
    - **Who:** our admin (`STAFF_ADMIN`) and team (`STAFF_TEAM`) act as our admin and team; an organisation's user (`ORG_ADMIN`, `ORG_MEMBER`) as that entity's user (`actor_entity_id`), so only on faces in its entity's media, with its links put to our team as `confirm_link` proposals. Each acts as `portal:<user ID>`.
    - **Actions (F5 parts 1 and 2):**
      - LINK of one group or one face; UNLINK of one group (naming the group's person, or it is refused) or of one face (as the CLI's `unlink --face`).
      - DEFINE of one group or of faces as a new person, keeping the portal's `person_ref` with the person (`analysis.persons.person_ref`, migration 00034; a reference already used is refused), whose number comes from that reference (below). With `seed_account_id` (our team only), the person is seeded from that account in the same action, which one undo takes back.
      - MERGE_GROUPS, several groups into one, in one action that one undo takes back. MERGE_PERSONS (our team only), as the CLI's `merge-persons`; the withdrawn person goes out with `merged_into` (`analysis.persons.merged_into`, migration 00035).
      - MOVE of one face, or of up to 200 at once (since 26 Dec; the contract allows it from v1.19.0), all or none, from its group (`from_group_id`) or its person (`from_person_id`), both checked, to another group, a new one, or a person (`target_person_id`: linked, staying in its group).
      - NOT_A_FACE of several faces in one action; ACCEPT and REJECT of a proposal (`prop:<n>`; the reason is kept as the note).
      - UNDO: our team undoes anything; an organisation's user undoes any action of its own organisation's users (the contract).
      - Faces are linked one by one: an organisation's user's link of a face becomes a `confirm_link` proposal for that face, as for a group.
    - **A person's number** (since 25 Dec, migration 00058; the contract's rule, `core.PersonNumber`): the `n` of `person:<n>` is the first 53 bits of the SHA-256 of `person_ref`, no longer a counter, so the same `person_ref` is the same person on any database. A person made with the CLI gets theirs from a reference made from the action's ID, which isn't kept. `analysis.person_numbers` holds every number ever used or named by an erasure: a DEFINE whose number is in it (another `person_ref`'s, or an erased person's) is refused as a conflict.
    - **A face, group or proposal made after the action** (its `occurred_at`, which must be the portal server's time, with 5 minutes' slack) is refused as not found: those numbers are still counted, and after a restore from a backup a number may be given again, to something else.
    - **After a restore of our database from a backup:** the consumer reads on from its committed offset, so the actions applied since the backup are missing. To take them again: (1) stop the reader (`actions.enabled: false`); (2) reset the group `analysis-face-actions` to the start; (3) turn the reader on and let it finish; (4) only then have the erasure requests read again, so that somebody defined again in step 3 is erased again. Actions kept in the backup change nothing; those on something made after the backup are refused as not found (answered so on the outcomes topic, even if they were answered APPLIED before) and must be taken again by hand.
    - **Kept:** an applied action is in `analysis.face_actions` under the portal's action ID, like the CLI's (so a proposal's `decided_by_action_id` is set); the same action again changes nothing (`replayed`). A refused one is kept in `analysis.face_action_refusals` (migration 00034) with who took it and a reason category only: `refused` (against the rules: a face outside the entity's media, a group linked already, a proposal decided, ...) or `invalid_id` (a proposal ID that isn't `prop:<n>`, or a number too large). Read again, it is passed over (`replayed`). One refused as `not_built` by part 1 is tried again, and takes the new reason if it is refused. To see why one was refused, take the same action with the CLI (`sb-analysis faces ...`), which prints the reason.
    - **Answered (contracts v1.13.0, D-102):** every action is answered on `analysis.face_action_outcomes.v1` (compacted, keyed by the action ID) through the outbox: APPLIED (in the same transaction as the action), or REFUSED with a class. No names and no text.
      - Classes: `out_of_scope` (a face outside the entity's media), `not_found` (a face, group, person, proposal or action it names doesn't exist, or no longer does), `proposal_not_open`, `not_allowed` (the actor may not take it: an organisation's user seeding, merging people, confirming a link, undoing another organisation's action), `invalid` (malformed), `conflict` (the target's state doesn't allow it: reload and try again). The portal shows an organisation's users `out_of_scope` and `not_found` as one wording.
      - An organisation's user's action that names a face outside its media is answered `out_of_scope` first, whatever else is wrong with it: the faces and groups it names, those of the proposal it decides, or those the action it undoes changed. So a refusal never tells an organisation anything about a face outside its media.
      - One outcome per action: the first is kept in `analysis.face_action_outcomes` (migration 00043) and sent again unchanged (same event ID, result, reason and `decided_at`) whenever the action is read again.
      - The outcome names the group the action made (`group_id`, contracts v1.19.0, migration 00066): a `MOVE` without a target, or one face unlinked from a person's group. One decided before that stays without it.
      - An action decided before outcomes were kept is answered the first time it is read again, from what was kept: applied, or refused as `invalid` (`invalid_id`), as `out_of_scope` (an organisation's user's) or as `conflict` (our team's), decided when it was.
      - A record that fails the contract but names a well-formed action ID is answered `invalid`.
      - The platform makes the topic (Write for analysis); we never create topics. Until it exists the outcomes wait in the outbox and go out once it does (`sb_analysis_outbox_held`; `AnalysisPublishRefused` fires after 30 minutes); nothing is lost. Make it before this version runs with face actions on.
    - **Logged** with the action ID, the action and the outcome only: never a name, a person, an account or the engine's message. A record that fails the contract is counted (`invalid`) and passed over, its log line carrying the action ID when well formed.
    - With the face tables not made yet, an action is tried again, not refused.
  - **Erasure (D-098):** applying an account's erasure unlinks its profile pictures and banners. A file no other media carries goes with its faces, and its crops are deleted from the bucket by the media role, within a minute (they wait in `analysis.face_crop_deletes`). The faces leave their groups, whose counts and centres are worked out again. Faces in its posts' photos stay, under its replacement ID. A person's erasure (`person:<n>`) deletes the faces linked to them and their person record; their groups open again. In record mode, production's mode today, nothing changes. See [Erasure](#erasure).
- **Watch:**
  - `sb_analysis_face_files_total{outcome}`, the files looked at:
    - checked: sent and kept;
    - reused: the same file looked at before;
    - unreadable, refused;
    - unavailable: the server or bucket failed, and the file comes back;
    - missed: near its deadline, analysed without its faces. Steady `unavailable` or any `missed` means the server or the bucket needs a look.
  - `sb_analysis_face_requests_total{outcome}`: ok; unreadable (an image OpenCV can't read); refused (too large, or a setting out of range); error (may pass on a retry).
  - `sb_analysis_face_request_seconds`, per image.
  - `sb_analysis_faces_total{outcome}`: kept, small, turned, over_limit, blurred; duplicate (a video's same person, a better face of them kept; also counted in kept, which is per frame).
  - `sb_analysis_face_avatars_total{outcome}`, commenters' pictures: checked (took a slot of the day's cap), reused (looked at before, no slot), capped (waiting for the next day), dropped (over the cap near the deadline, no faces). Steady `dropped` means the cap is too low for the inflow.
  - `sb_analysis_faces_matched_total{group, person}`: group joined or new; person linked, possible or none.
  - `sb_analysis_faces_same_picture_total`: faces kept out of a group they qualified for, because it holds another face of the same picture. Each is a likeness that was wrong (or a picture that shows one person twice). Compared with `faces_matched_total{group="joined"}`, more than about 1 in 100 means the lines are too low.
  - `sb_analysis_faces_regrouped_total{outcome}`: a regrouping's faces: released (waiting for the matcher again), back (put back), kept (not put back, a person's hand was on them since); `sb_analysis_faces_regroup_left`: faces in the groups still to do.
  - `sb_analysis_faces_cleaned_total{outcome}`: a clean-up of the named people's groups: middle, near, decided (they stay), left (waiting for the matcher again), alone (in groups left as they are), unsuggested (elsewhere, no longer somebody's possible match), back, kept (as above).
  - `sb_analysis_face_proposals_total{kind}`: merge, possible_match (new proposals only).
  - `sb_analysis_faces_published_total{topic}`: person, group, proposal, media records written to the outbox; `tombstone`; `tombstone_again` (the second one, 90 minutes later).
  - `sb_analysis_face_publish_queue`: changes waiting for the publish job. It should stay near 0. A climb with the log line `loop failed` (`loop=face-publish`) means the job is failing; without it, the job is slower than the changes come. It asks the database a fixed number of times a round, for up to 1,000 changes (since 25 Dec; before, about three times for each change, which on a busy server was slower than 48 pictures a second).
  - `sb_analysis_faces_unmatched`: faces waiting for the matcher. It should stay near 0; a steady climb means the matcher is behind or failing (its log line `face-match`).
  - `sb_analysis_face_crop_deletes_total{outcome}`: deleted, failed (tried again).
  - `sb_analysis_face_actions_total{action,outcome}`: the portal's face actions (F5): applied, replayed, refused, invalid_id; invalid (a record that fails the contract). Log lines `face actions: action` and `face actions: action refused`.
  - `sb_analysis_face_action_refusals_total{reason}`: the portal's face actions refused, by class as answered (counted when first decided).
- **Legal:** the owner's lawyer approved the plan (D-097, 20 Dec). The points put to the owner are kept in section 10 of the design note. Production erasure stays in record mode until the master says otherwise.

## The logo finder's test

A test, **off by default**: our own server looks for logos in at most 500 of our stored pictures, and a person says how good that was. What it is and what comes after it: [the design note](../design/logos.md). No AI provider, no cost, no topic; it writes to its own two tables only.

**1. Build the image** `analysis-logos-trial` of `deploy/docker/Dockerfile` (about 1.3 GB, the two models are in it).

**2. Run the Job.** It needs migration 00085, so the release comes first.

```yaml
logoTrial.enabled: "true"
logoTrial.run: "1"
logoTrial.image.repository: <the platform's registry>/sb-analysis-logos-trial
```

- **What it takes:** 2 processors at most and 3 GiB of memory (2.1 GB were used in the trial). It asks for a tenth of a processor, so that faces and speech go first; `logoTrial.priorityClassName` can put it lower still.
- **How long:** 15 to 18 seconds of one processor a picture: 1.5 to 2 hours for 480.
- **It rests from 03:30 to 09:00** (Iraq time; another time: `"--quiet", "HH:MM-HH:MM"` in `logoTrial.args`). The Job may take 12 hours in all.
- **Which pictures:** 50 of each platform at random, and 7 pages of each with 10 pictures. Those that still wait for the paid reading come first, because a collector deletes its file within 10 minutes of it. All files are fetched at the start.
- **The live worker, its queue and the acknowledgements aren't touched.**
- **A run that broke off** goes on by itself (three times). A new `logoTrial.run` draws new pictures.

**3. Read the counts** at the end of the Job's log, or again with:

```bash
ssh root@SERVER "k3s kubectl -n analysis exec deploy/<release>-analysis -- sb-analysis logos report --run 1"
```

- `gone or unreadable`: the file was deleted before it could be fetched. Twice as many as needed are drawn for that.
- `places a picture` says how many a person or a later step would have to look at. Many of them are no logos; only the page shows how many.
- `The paid reading named a logo in N of these pictures`: whether the finder has a place there too. It doesn't say that it is the same logo.

**4. Get the page,** from a computer with the server's SSH key. Only the page goes to standard output.

```bash
ssh root@SERVER "k3s kubectl -n analysis exec deploy/<release>-analysis -- sb-analysis logos sheet --run 1" > logos.html
```

- One file that loads nothing from outside, for a phone or a computer, about 30 minutes. Every tap is saved in the browser, so it can be closed and gone on with.
- **It holds pictures of people.** Keep it on that computer, out of git and chats and off GitHub, and delete it when the marks are sent.
- On an iPhone, open it in a browser: the preview in Files or Mail doesn't run the page.

**5. The marks:** the page ends with one line of numbers, nothing of the pictures. It can be sent in a chat.

```bash
ssh root@SERVER "k3s kubectl -n analysis exec deploy/<release>-analysis -- sb-analysis logos score --run 1 'CODE 1.2+0 2+1 g1s'"
```

The line begins with the page's code: marks of another run or another page are refused.

**6. Clear the run within 7 days** of step 2: our server keeps pictures no longer (D-147), and the tables hold smaller copies of 70 of them and a piece of every place found.

```bash
ssh root@SERVER "k3s kubectl -n analysis exec deploy/<release>-analysis -- sb-analysis logos clear --run 1"
```

Then `logoTrial.enabled: "false"`.

## Accounts by name

Since 20 Dec 2026 (the owner: "Show the names and all information of all accounts/pages not just codes"), every account a contract record names is kept in `analysis.accounts` by its latest handle, display name and link. That covers a post's account and author, a comment's author, and the accounts a post mentions, tags or has as co-authors; fbs's posts give their page's name. An unchanged name writes nothing. A comment whose author the platform hides has no name: the platform never sends it.
- The agent views `agent.items`, `agent.texts` and `agent.mentions` show `source_handle`, `source_name`, `author_id`, `author_handle` and `author_name` next to the IDs.
- **On the published records** (contracts v1.3.0/v1.4.0): `analysis.result.v1` carries `account_handle`, `account_name`, `author_handle` and `author_name`; `analysis.media.v1` carries the account's and, for a file whose item has another author (a comment's photo), `author_id`, `author_handle` and `author_name`; `analysis.author.v1` carries `author_handle` and `author_name`. They are the latest known names from `analysis.accounts`, read when the record is written (one read for a whole batch of results); an account with no stored name falls back to the item's source name. A hidden author has none.
  - **Erasure:** a record already published keeps the name until the topic's retention ends (the platform sets it; `configs/topics.yaml` has 7 days for `analysis.result.v1` and `analysis.media.v1`, 30 for `analysis.author.v1`); records written after the erasure have none (its `analysis.accounts` row is gone). Applying the erasure publishes them again under the replacement ID, without names (D-098 E2; see [Erasure](#erasure)).
- Unchanged: tagged people's names are still hidden in text sent to the AI provider, and phones and emails are masked in `agent.texts`, until the owner decides otherwise (a legal point put to the owner).
- With `analysis.erasure.mode: apply`, an account's personal-data erasure (D-098) deletes its row, and records naming it later don't add it back.

## How a match was found

Since 20 Dec 2026 (contracts v1.4.0; the master confirmed the rules), the published records say how each mention and topic was found:
- **Mentions** (`entities[].matched_by`, `match_score`): `keyword` with score 1 when the entity finder saw one of the entity's aliases in the text, unambiguously; this is the same finder that fills `matched_entity_ids`, but tracked or not. Otherwise `ai`, with the model's confidence (0 to 1). Image and video mentions are always `ai`, on `analysis.result.v1` and `analysis.media.v1`.
- **Topics** (`topic_matches` on `analysis.result.v1`): one per topic in `topics`, `matched_by: ai`, score 0. The model gives no confidence per topic; asking for one would change the prompt and analyse everything again.
- **Names found without the AI** (`named_entities`; `analysis.entities.publish_named`, off by default; contracts v1.21.0, since 2 Jan 2027): the names of our list that stand clearly in an item's own text, whether the AI gave them or not. Today's two readings of 446 posts left out 325 of 676 such names. Each has the list's ID, name and type, and no mood: it says that the name is there, not what is said about it.
  - **Which:** only names of several words that one entry alone has; only public people, organizations, media outlets and brands; not the name of the page it is on; not a name that is only part of a longer one ("Baghdad" in "University of Baghdad"). Not a spelling known only from the portal, as that would show what a client follows. A tagged person isn't taken for a public one of the same name.
  - **It costs nothing** and asks nobody. The instructions stay as they are, and nothing is read again.
  - **An empty list means "none" only from the day it is on.** Tell whoever reads the field which day that is. Older results aren't filled in later; one that is sent again for another reason gets its names then.
  - A name can be in `entities` and here. Count an entity once per item.
  - **Watch:** `sb_analysis_named_entities_total{platform,type}` rises. In ClickHouse: `item_analysis.named_entity_ids`.
  - **Off again:** new results have an empty list. Those already sent keep theirs.
- **A result that is sent again** (a drawn comment now among its post's top ones, a post that came under another ID) also says again how it was found (`routing`, `matched_entity_ids`, `matched_by`), since 2 Jan 2027. None of this is stored, so it is worked out anew from the text and today's list. Before, such a result went out without it.
- **Not yet:** `embedding` matches. They wait for embeddings to run on the new server (an anchor per topic, and a second record for the item, its shape to be decided then).

## Keyword variants

Since 20 Dec 2026 (the owner), each keyword of the owner's list gets the other ways people write it: Iraqi dialect, Arabizi, nicknames, misspellings, Kurdish, hashtags. Claude Haiku finds them, on its own budget line.
- **The list:** the Secret `keyword-list` (key `keywords.tsv`), written by the platform's bootstrap, never in git. One keyword per line: `keyword<TAB>language` or `keyword<TAB>language<TAB>group`, with `#` comments allowed. It is read with the shared reader, `contracts.ParseKeywordLine` (contracts v1.5.0), so every service derives the same IDs. The keyword's ID is `contracts.KeywordID(group, language, keyword)`. The group is the third column or, without one, the keyword, both through `contracts.KeywordGroup`: an ASCII term becomes a slug (`Zain Iraq` → `zain-iraq`), any other term a stable `k-` hash. To tie spellings together, give them the same group (`بغداد` and `Baghdad` both `baghdad`). A line without a keyword or a language, or whose language isn't an ISO 639 code, is left out; the log line `keyword lines left out` gives the count and the first line numbers (never the words), and `sb_analysis_keywords{state="skipped"}` counts them.
- **On:** `keywords.enabled: true` in the chart mounts the Secret on the component that runs the scheduled jobs (the `rollup` role) and sets `analysis.keywords.file`. The Secret is optional: until it exists the job logs `keyword list not there yet` once and waits. An empty list changes nothing (a bootstrap still writing it would otherwise unlist every keyword).
- **Flow:** every `analysis.keywords.every` (10 minutes) the job reads the list and copies it to `analysis.keywords`. New keywords, and keywords whose spelling changed, go to the model `per_request` (10) at a time; their variants (at most `max_variants`, 30) land in `analysis.keyword_variants`, in the contract's languages: `ar`, `ar-Latn` (Arabizi), `ckb`, `kmr`, `en`. An unchanged keyword never runs again: its input hash covers the keyword, group, language and prompt version, so a new prompt version runs every keyword once.
- **Nothing is deleted:** a keyword off the list is marked `listed = false` and keeps its variants. A variant a later run drops keeps its row; the current ones have `last_version` equal to the keyword's `version`.
- **Failures:** a failed request, or a keyword left out of the answer, waits 10 minutes, then doubling up to a day. The budget reached, or the provider's circuit open, defers the rest to the next run without counting a try.
- **Budget:** `analysis.keywords.route.daily_usd` ($1), inside `analysis.budget.daily_usd`. Requests are logged in `analysis.provider_requests` on route `keywords`, with `keywords:<n>` for each keyword, never the keyword itself.
- **Watch:** `sb_analysis_keywords{state}` (listed; pending: listed and still to run; skipped: lines left out), `sb_analysis_keyword_runs_total{outcome}` (expanded, failed), `sb_analysis_cost_usd_total{route="keywords"}`.
- **For the collectors:** each run's variants go out on `analysis.keyword_variants.v1` (contracts' `KeywordVariants`), a compacted topic keyed by the keyword ID. Each record is the keyword's whole current set, with its `version` (keep the highest); the latest record per key is the one that counts. When a keyword leaves the list, its key gets a tombstone (no value). When it comes back, its current set is published again without a new run. The records go through the outbox, in the same transaction as the tables (an outbox row without a payload is a tombstone, migration 00017). A variant marked `ambiguous` (also a common word or another name) should be matched only together with other evidence.
  - **The topic:** the platform creates it, compacted. Until it exists, the relay holds these records and retries (`sb_analysis_outbox_held`); other topics are not held up. On a local broker, `sb-analysis kafka-topics` creates it compacted.
  - **Watch:** the log line `keyword list changed` counts `republished` and `tombstoned`; `sb_analysis_published_total{topic="analysis.keyword_variants.v1"}`.

## The keyword list that grows (REQ-027)

Since 20 Dec 2026 (the owner's D-094; the master's answers the same day; design in [`keyword-discovery-plan.md`](../master/keyword-discovery-plan.md)). Once a day, analysis counts the hashtags and short phrases in items matched to a keyword group, and the terms that keep coming back or are rising become **candidates**. Entities approved in the last week that appear in those items become candidates too. A model checks each candidate, and accepted terms become **active** until they stop matching (no cap by default: the owner's D-095, 20 Dec 2026). Active terms go to the collectors on `analysis.discovered_keywords.v1` (contracts v1.7.0; below). No person approves each term (the master, 20 Dec): terms go live automatically, and a person can block or pin any term.
- **On:** `analysis.keywords.discover.enabled: true`. Off by default. It needs the owner's list (`keywords.enabled` in the chart, which sets `analysis.keywords.file`). It runs on the component of the scheduled jobs (the `rollup` role). The count costs nothing; the model check runs on the keywords route (below).
- **Matched items:** an item is matched to group G when its text has one of G's keywords or one of their current unambiguous variants (the matcher of the D-093 brand reason), or its current analysis mentions the tracked entity whose ID is G. Discovered terms never count as a match (no drift). Posts and comments are counted, including comments held unread under D-093.
- **When:** every `every` (1 hour) the job looks for a day to count. An Iraq-time day is counted once, `settle` (3 hours) after it ends, so at 03:00 the next day. On the first run, the `backfill_days` (7) before yesterday are counted too, which gives rising terms their baseline at once. A day is counted in two passes over its items: first the matched items' terms per group, then the kept terms among all items. A database lock keeps two replicas from writing the same day.
- **Terms:**
  - hashtags, from the record and the text;
  - phrases of 1 to `max_words` (3) words holding no stop word (Arabic, Iraqi dialect, Kurdish, English);
  - an approved entity's name.
  - Normalised as keyword matching normalises (letter forms, diacritics, tatweel, Latin case).
  - Left out: tagged accounts' names, links, @handles, e-mail addresses, phone numbers, numbers, and one-word phrases under three letters.
- **Kept per day** (counts and public terms, never item text):
  - `analysis.keyword_discovery_days`: items, matched items, groups, terms kept, seconds;
  - `analysis.keyword_group_daily`: matched items per group;
  - `analysis.keyword_term_daily`: per group, the terms with at least `min_daily_items` (2) items, at most `max_daily_terms` (2000), the most items first. Authors and sources are distinct per day, capped at 8 and 4, so a sum over days can count one author twice. A Facebook writer counts by the number, else by the handle, never by a code (`pfbid...`) alone.
  - `analysis.term_background_daily`: those terms' items among all the day's items.
  - `analysis.keyword_term_totals` (migration 00021, D-095): a running total per group and term over every day counted, with no window. Each counted day adds every term of the group's matched items with at least one item (at most `max_daily_totals`, 20,000, per group and day, the most items first), its items among all items, the group's matched items and all items (for the lift), and the items on its last day. Authors and sources are sums of the daily counts. The migration filled it from the days counted before it, whose terms seen once a day were not kept.
  - Memory is bounded by `max_terms_in_memory` (1,000,000): past it, terms seen once so far that day are dropped (`pruned` in the log line).
- **Candidates** (terms seen on the counted day, by their running totals: the owner's D-095, "5 times, without a timeframe"):

  | Source | Rule |
  |---|---|
  | `rising` (checked first, so a trending term says so) | once the 7 days before are counted: at least 10 items on the day and 3× the 7 days' average (a phrase also with the lift) |
  | `hashtag` | at least `min_items` (5) items in all, over every day counted (`min_authors` and `min_sources` are 1: no rule beyond the items) |
  | `phrase` | the same, and at least 3× more common in the group's matched items than in all items, on the days it was seen (the lift) |
  | `entity` | an entity approved from the review queue in the last 7 days (never a private person) whose name or alias is in at least `min_entity_items` (5) of the group's matched items in all |

  - The 7 days before come from the kept daily rows (2 items a day or more), so a term seen once a day reads low there.

  - Never candidates: the owner's keywords and variants, a phrase holding one of them as whole words (a search for the keyword already finds it), and blocked terms (`analysis.keyword_overrides`, or state `blocked`).
  - At most `max_candidates` (200) per group per pass, the most items first.
  - New terms go to `analysis.discovered_keywords` in state `candidate`. A term already there keeps its state and gets fresh evidence (items, authors, sources, trend, lift).
  - Nothing is deleted.
- **The model check** (every pass, hourly, once the latest day is counted):
  - Who is asked: terms never decided (candidates, and a pinned term once unpinned); rejected terms found again on the latest day, once `ask_again_after` (30 days) has passed or their items reached `evidence_factor` (3) times those they were rejected on; accepted or active terms after `recheck_after` (30 days). Pinned and blocked terms are never asked. Never-asked terms go first, then the most items.
  - How: `per_request` (25) terms in one request, at most `max_requests` (20) a pass, on the keywords route (`analysis.keywords.route`, Claude Haiku) within its budget line (`daily_usd`, $1, shared with the keyword variants) and the day's budget. About 4k input and 1.5k output tokens a request, about $0.0012. A budget reached or a provider down puts the rest off to the next pass. Each request is logged in `analysis.provider_requests` on route `keywords`, with numbers as references, never the terms.
  - What the model sees: every group with its keywords and variants (a term's own group with up to 15, others with 3; past 40 groups only the request's own groups), the entity's name and type for a tracked group or an entity term, the evidence (items, authors, accounts, trend) and up to `snippets` (3) extracts of `snippet_runes` (200) from the group's items of the last `snippet_days` (3) days. **Extracts come only from items analysis reads, never from a comment held unread (D-093).** Tagged accounts, links, e-mail addresses and phone numbers are masked. Extracts are not stored.
  - What it answers per term: accept or reject, the group it belongs to (it may move a term to another group shown), relevance (0 to 1), generic, spam, unsafe (a private person's name, a slur, sexual or violent terms, anything a collector should not search), ambiguous, language and a short reason.
  - **Accepted:** accept, relevance at least `min_relevance` (0.7), and not generic, spam or unsafe. Accepted in another group: the term is accepted there and rejected where it was found. A term left out of the answer is asked again 6 hours later.
  - Every decision is kept in `analysis.discovered_keyword_decisions` (append-only) with its evidence, model, prompt version (`dk1`) and request ID.
- **Active terms** (the lifecycle, every pass, after the check):
  - The score is the decision's relevance times the evidence, 1 − e^(−items/20).
  - Active: accepted, with a matching item in the last `expire_after` (1080h, 45 days: D-095).
  - **No cap** (D-095: "no limit for the terms per brand"). `max_per_group` and `max_active` are 0, which means no cap. They stay as an emergency lever: set above 0, only the best by score of a group, or in all, are active, and the rest wait as `accepted`.
  - A term with no matching item for 45 days becomes `expired`. It comes back without a new model call when items match it again (its last match is followed for 30 days after it expires).
  - A pinned term is always active, with no expiry, outside any cap. A blocked term is never active and never a candidate.
  - States: `candidate`, `accepted`, `active`, `rejected`, `expired`, `blocked`. The version of a term grows when it becomes or stops being active, and when an active term's score or expiry changes, or a new decision on it is kept.
  - A term's keyword ID (`contracts.KeywordID` of group, language and spelling) is set once, and the language it was set with stays: a later decision in another language is kept in the decisions only.
- **Everyday words** (since 2 Jan 2027; `analysis.keywords.discover.everyday`, **off** by default, no cost):
  - **Why:** the lift compares a group's items with all our items, and nearly all of those are Iraqi. So a word of ordinary news Arabic ("regarding", "salaries") looks special to a group, and the model sees only extracts that are about the group. Such a word then counts foreign channels as being about Iraq, and the collectors search with it.
  - **What is compared:** once a day, after the count and the check, every discovered term that isn't rejected (the blocked ones too, as a check on the rule) and every current variant. Over the posts of `days` (28): how often a term stands in the posts of accounts tied to Iraq, against those of accounts from abroad. Arabic and Latin terms each among the posts in their own script. At most 300,000 posts a side, always the same ones.
  - **Tied to Iraq:** an Iraqi place (`account_locations`), or at least half of the commenters' clear comments of 8 days Iraqi or Kurdish. **From abroad:** no Iraqi place, 20 posts or more, fewer than 1 in 10 of those comments, fewer than 1 in 10 of its posts with one of the list's own keywords, and never a page that one of the portal's organisations owns or watches. Both need 50 clear comments, but for the place. Every other account is left out. A post from abroad that names one of the list's own keywords isn't counted against a term.
  - **An everyday word:** less than `times` (3) times as frequent at accounts tied to Iraq, and seen in at least `min_posts` (5) posts of at least `min_accounts` (2) accounts from abroad. With fewer it brings next to nothing from there and stays as the model said. Once found, a word counts again only from one and a half times the line on, so that it doesn't go back and forth.
  - **`enabled`** compares and keeps the counts beside the model's answer (columns in `analysis.discovered_keywords` and `analysis.keyword_variants`, a line a day in `analysis.keyword_comparisons`; migration 00096). Nothing changes for anybody.
  - **`apply`** lets the rule act. An everyday word goes out with `ambiguous: true`, on both topics: the collectors count it only beside another term and never search it. A new term waits as `accepted` until it has been compared. An account that was found by a search with an everyday word, or with one a person blocked, isn't "found by a keyword" in its candidate score any more. A pinned term stays as the person set it. What counts as naming a client's brand here doesn't change.
  - **Look first:** `sb-analysis keywords everyday [--days 7]`: the comparisons, and the words by kind and by how many times as frequent they are. The line of the blocked ones says how many of them the rule finds by itself. Counts only, no word.
  - **Good to know:** the variants of a keyword that is new in the list go out at once, and are compared at the next day's count. With fewer than 1,000 posts on a side nothing is compared (one warning, `search words not compared`), and with `apply` new terms then wait: turn `apply` off.
  - **Watch:** `sb_analysis_compared_search_words{kind,count}`; the log lines `search words compared with posts from abroad` and `keyword discovery` (`everyday_changed`, `waiting_comparison`).
  - **Off again:** with `apply: false` every word goes back to what the model said, at the next pass.
- **For the collectors** (REQ-027 PR 3; `analysis.keywords.discover.publish`, on by default):
  - Each pass, in the lifecycle's own transaction (the outbox), every term changed since it was last published goes out on `analysis.discovered_keywords.v1` (contracts' `DiscoveredKeyword`), a compacted topic keyed by the keyword ID: an active term's record, or, for a term the topic holds that stopped being active (expired, blocked, rejected at its recheck, moved to another group, out of a cap when one is set), a **last record that has already expired** and then a **tombstone**. Nothing goes out for terms never active.
  - The last record: the term at its new version, not pinned, with `expires_at` and `decided_at` both the time it was withdrawn, and the model only when the model rejected it at a recheck. A reader that drops tombstones (a table keeping each key's highest version, as ClickHouse does) still sees that the term ended: a term is live while `expires_at` is empty (pinned) or later than now. Collectors behave the same either way.
  - A record: spelling, group, language (the one its keyword ID holds), script, entity, source (`PINNED` while a person's pin holds; a term a pin added, once unpinned, by its own form: an entity's name, a hashtag or a phrase), score (1 for a pinned term the model never weighed), ambiguous, pinned, first seen, last matched, expiry (none when pinned), evidence (D-095's totals over every day counted; trend over 7 days), the decision's time (the pin's for a pinned term), version (from 1; keep the highest), and provenance (the decision's provider, model and prompt version).
  - `analysis.discovered_keywords.published_version` and `live` record what went out. With `publish: false`, changes wait and go out once it is back on; nothing is lost.
  - The pin and block commands publish at once, with the same switch.
  - **Watch:** `sb_analysis_discovered_keyword_changes_total{change="published"|"withdrawn"}` and `sb_analysis_published_total{topic="analysis.discovered_keywords.v1"}`; the log line `keyword discovery` counts `published` and `withdrawn`.
- **Pins and blocks** (a person's word always wins over the model; from the CLI, or from the portal on `portal.keyword_actions.v1`, below):
  - `sb-analysis keywords pin --group G --language L [--by who] [--note why] TERM`: always active in group G. The language is ar, ar-Latn, ckb, kmr or en. A term discovery has not found is added (source `pinned`).
  - `sb-analysis keywords block [--group G] --language L [--by who] [--note why] TERM`: never active; without `--group`, in every group. Blocking a pinned term lifts the pin. The language (as for a pin) is kept with the block and published; it doesn't narrow the block, which covers the spelling in its group whatever the language.
  - `sb-analysis keywords unpin --group G TERM` and `sb-analysis keywords unblock [--group G] TERM` lift them. An unpinned term goes to the model like any other.
  - TERM is a hashtag with its `#`, or a phrase. G is the group as the list writes it (`zain-iraq`).
  - The command applies the lifecycle at once and prints counts, not terms. Every override stays in `analysis.keyword_overrides`, with who lifted it and when.
  - **Published** (contracts v1.10.0; with `analysis.keywords.discover.publish`): every pin and block goes out on `analysis.keyword_overrides.v1`, compacted, key `kwo:<n>` (the override's number), in the lifecycle pass's transaction: when set (version 1) and once more when lifted (version 2, with `lifted_at`). A record holds the kind, group (empty for a block on every group), language, spelling, keyword ID (`contracts.KeywordID`; empty without a group), note, when it was set, and the portal's action IDs that set and lifted it (empty from the CLI). So the portal can list live pins and blocks and offer to lift them.
  - Overrides set before 20 Dec (migration 00032) had no language. They take the language of their term's keyword ID (in their group; for a block on every group, in any group). One whose term discovery never found stays off the topic, counted as `overrides_waiting` in the log line `keyword discovery`. To publish it, lift it and set it again with `--language`.
- **The portal's keyword actions** (`portal.keyword_actions.v1`, contracts v1.10.0):
  - **On by default:** `analysis.keywords.discover.actions.enabled` (consumer group `analysis.keywords.discover.actions.consumer_group`, default `analysis-keyword-actions`). The platform made the topic and gave analysis read access on 20 Dec (#266). `false` stops reading; what was applied stays. The ingest role reads it from the start in its own group and commits only what it has applied. It works whether or not the daily discovery runs, with the discovery settings (`expire_after`, `ask_again_after`, the caps, `publish`).
  - **What each does:** add pins a new term in its group (created with source `pinned`, and the entity it names); pin keeps a found term (by its keyword ID) active; unpin lifts the pin; block blocks a term by its keyword ID (in its group) or by its words (in its group, or in every group), lifting a pin there; unblock lifts a block the same way (by keyword ID: in the term's group only); remove lifts the pin and records a person's reject (model `person`, the action's ID as `request_id`), so the term is withdrawn now (a last record, then a tombstone) and the model is not asked about it again before `ask_again_after`, unless its items triple. Each batch is settled and published at once (when another replica is settling, at the job's next pass).
  - **Kept:** every action, with who took it, what it named and its outcome, in `analysis.keyword_actions` (migration 00033). The same action again changes nothing (`replayed`). One older than an action already applied to its term is `stale` and changes nothing (actions are keyed by their ID, so two on one term may arrive out of order).
  - **Refused, kept, and logged with the action ID only:** an organisation's user (`refused_organisation`, until keyword groups are linked to client entities); the owner's keyword or one of its current variants, in any group (`refused_listed`: the owner's list never changes here); a keyword ID no term has (`refused_unknown_keyword`); a group not in the list (`refused_unknown_group`); words that make no term (`refused_invalid_term`); add or pin of a blocked term (`refused_blocked`).
  - **The answer to the portal** (`analysis.keyword_action_outcomes.v1`, contracts v1.17.0; `analysis.keywords.discover.actions.outcomes`, **off** until the platform has the topic):
    - Applied, unchanged, or refused with a class: `NOT_ALLOWED` (an organisation's user), `LISTED`, `NOT_FOUND`, `UNKNOWN_GROUP`, `BLOCKED`, `SUPERSEDED` (a newer action on the term was applied already) or `INVALID`. With it goes the term's keyword ID, unless the action is about more than one term.
    - Each action has one answer, kept in `analysis.keyword_action_outcomes` (migration 00054) and sent again unchanged when the action is read again. Turned on, it answers the actions applied before, once.
    - A record that fails the contract is answered `INVALID` when its action ID can be read. That ID is then used up: a corrected action needs a new one.
  - A record that fails the contract is counted (`invalid`) and passed over; its log line carries the action ID when well formed, never the record's keyword ID, group or words.
  - **Watch:** `sb_analysis_keyword_actions_total{action,outcome}`, and the log lines `portal keyword action` and `keyword actions settled`.
- **To look:** `sb-analysis keywords discovered [--days 8]` shows the days counted and the discovered terms per group and state. It shows counts only: no term and no keyword of the owner's list. The log lines `keyword discovery counted a day` and `keyword discovery` give counts only too.
- **Watch:**
  - `sb_analysis_keyword_discovery_days_total{outcome}` (counted, failed);
  - `sb_analysis_keyword_discovery_items_total{kind}` (all, matched);
  - `sb_analysis_keyword_candidates_total{source,outcome}` (added, refreshed);
  - `sb_analysis_keyword_checks_total{outcome}` (accepted, moved, rejected, skipped, failed, deferred): many `deferred` means the keywords route's budget line is too small or the provider is down;
  - `sb_analysis_discovered_keyword_changes_total{change}` (activated, deactivated, expired, blocked, published, withdrawn; overrides: pins and blocks published);
  - `sb_analysis_discovered_keywords{state}`;
  - `sb_analysis_cost_usd_total{route="keywords"}` (the variants and the check together).
- **A day that failed** is tried again at the next pass. A day the job could not reach is never counted later than `backfill_days` after it.
- **Erasure:** these tables hold counts and public terms, not items or authors. Erasure touches none of them.
- **Off:** `analysis.keywords.discover.enabled: false`. Everything counted and decided stays.

## Candidate scores

Since 20 Dec 2026 (the owner; contracts v1.4.0; the master confirmed the design), every account a discovery source finds (`discovery.candidate.v1`) gets a relevance score on `analysis.candidate_score.v1`, so collectors check the best ones first. **Nothing is dropped for a low score** (D-092): low only means "check later".
- **On:** `analysis.candidates.enabled: true` (off by default). The ingest role then also reads `discovery.candidate.v1` and `content.account.v1` (no new Kafka permission: the analysis user reads `discovery.` and `content.` already), and scores waiting candidates every `analysis.candidates.every` (1 minute), `batch` (100) per transaction. Replicas share the work (row locks, `SKIP LOCKED`).
- **What is kept:** each candidate's latest record by its Kafka key in `analysis.candidates`; each account's bio and its language in `analysis.accounts` (columns `bio`, `bio_language`, from `content.account.v1`; the highest `envelope.version` wins, and a partial record never blanks a stored value); every published score in `analysis.candidate_scores` (migration 00018). Nothing is deleted outside erasure.
- **Score v1, no model, no cost.** Read: the account's display name and handle (`name`), its bio (`bio`), the candidate's evidence (`evidence`), and its analysed posts (`posts`: current analyses within `posts_window`, 90 days, at most `posts_limit`, 200). The account is found in `analysis.accounts` by the record's ID, else by its handle on the target platform; its stored names fill the score's account reference where the record has none. Each signal counts as an independent chance (`score = 1 − Π(1 − weight × strength)`, so it stays between 0 and 1 and no signal alone decides):

  | Signal | Weight |
  |---|---|
  | A keyword of the owner's list, or one of its current variants, in the name or handle (a handle like `zainiraq` also matches `Zain Iraq`) | 0.5 |
  | A keyword in the bio | 0.35 |
  | A keyword in the evidence (its `keyword_id`, or the evidence's keyword text; not an everyday word, with [`discover.everyday.apply`](#the-keyword-list-that-grows-req-027)) | 0.25 |
  | A tracked entity (the entity finder, unambiguous aliases only) in the name or handle | 0.6 |
  | A tracked entity in the bio | 0.4 |
  | A tracked entity in the evidence's keywords | 0.25 |
  | The candidate's own Iraq rules (`relevance.matched_rules`) | 0.3 |
  | An Iraqi place (the registry's places) in the name, handle, bio or evidence | 0.3 |
  | Arabic or Kurdish script in the name | 0.15 |
  | Distinct sources that saw it: × (1 − e^(−n/3)) | 0.3 |
  | Sightings: × (1 − e^(−n/10)) | 0.15 |
  | Share of its analysed posts mentioning a tracked entity: × share | 0.6 |

  For example, a tracked brand in the name, written in Arabic, with discovery's own Iraq rule scores 0.76 (high); a keyword-search hit seen once scores 0.32 (low), and 0.53 (medium) with an Iraqi place in its bio. An ambiguous variant or alias never counts on its own.
- **Bands:** `high` from `analysis.candidates.high` (0.7), `medium` from `medium` (0.4), else `low`. `relevance.relevant` is true for high and medium and left unset for low (undecided, never "drop").
- **The record** (`CandidateScore`): `relevance.score` is analysis's own score, 0 to 1 (the candidate's own score, on the collector's scale, is not carried); `matched_keyword_ids` are the list's IDs (a variant's hit counts as its keyword; the candidate's own valid IDs are kept); `matched_rules` keeps the candidate's rules and adds `place-<id>`, `script-arabic` and `lang-ckb` (Kurdish letters in the name or bio); `matched_entity_ids` are the tracked entities in the name, bio or evidence; `topic_matches` are the topics of its analysed posts, `matched_by: ai`, the score being the share of posts with that topic (the 10 closest, closest first, also in `topics`); `inputs` lists what was read; `candidate_event_id` is the candidate event scored; `provenance.analysis_version` counts the account's scores (keep the highest).
- **When it is scored again:** a new or changed candidate record, a new profile for its account, and every `rescore_every` (24 hours: its posts, the keyword list and the tracked entities change). A score is published only when it differs from the last one (its hash covers what was read and found, the rules' version and the bands); a candidate republished with only its outcome changed scores the same and is not sent again, so `candidate_event_id` stays the event first scored that way.
- **The topic:** the platform creates `analysis.candidate_score.v1`, compacted, with write for the analysis user. Until it exists, the relay holds these records and retries (`sb_analysis_outbox_held`); other topics are not held up. On a local broker, `sb-analysis kafka-topics` creates it compacted (and the two input topics).
- **Erasure (D-098):** an erased account's candidates and scores are deleted, and each published score gets a tombstone, so the compacted topic forgets it. A later candidate or profile for the account is dropped.
- **Watch:** `sb_analysis_candidates_received_total{kind}` (candidate, account), `sb_analysis_candidate_scores_total{outcome}` (published, unchanged, undecodable), `sb_analysis_candidates_pending` (should stay near 0; while the job fails, log line `loop failed` with `loop=candidate-scores`, it keeps its last value), `sb_analysis_published_total{topic="analysis.candidate_score.v1"}`; the log line `analysis: candidate scores`.
- **Later, not now** (the master, 20 Dec): Haiku for the medium band, and embedding topic matches, once the new server runs and the budget is back on.

## Account location (D-101)

Since 21 Dec 2026 (the owner's D-101; contracts v1.12.0; design note `docs/master/location-plan.md`), every account that states where it is gets a location on `analysis.account_location.v1`, compacted, keyed by its ID. L1 reads only what accounts state (no model, no cost); supporting and network signals come in later PRs.
- **On:** `analysis.location.enabled: true` (off by default). The ingest role then:
  - reads `content.account.v1` in a consumer group of its own (`analysis.location.consumer_group`, default `analysis-location`), from the topic's start, committing only what it has stored;
  - reads every post's and comment's author's display name and handle, as the record carries them, before the comment sample (D-093), so unread comments count too;
  - decides waiting accounts every `analysis.location.every` (1 minute), `batch` (500) per transaction; replicas share it (row locks, `SKIP LOCKED`);
  - publishes changed locations at the same pace, one pod at a time (an advisory lock).
- **Kafka:** read on `content.account.v1` (the `content.` prefix) and write on `analysis.account_location.v1` (the `analysis.` prefix; the platform made the topic, platform #276). The group `analysis-location` needs no platform change: the analysis user's group ACL is on `*` (the master, 21 Dec).
- **What is kept** (migration 00036), never the text a signal came from:
  - `analysis.location_inputs`: per account, the observations (kind, country, governorate, city, flag-like) from its own record and from its display name; whether it has a record of its own (`own_record`, also set by a record that states nothing); when it waits for the decision (`decide_after`). The highest `envelope.version` wins; a partial record only fills an account with nothing from a record.
  - `analysis.account_locations`: the decision per account with a stated location, kept as `UNKNOWN` when one it had is lost.
  - `analysis.location_published`: each account's last version and a hash of what went out (hash empty: withdrawn); `analysis.location_publish_queue`: accounts waiting for the publish job.
- **The decision:** the rules and weights in the design note (section 2). Flags and nationality words count only when nothing else disagrees; a tie gives `UNKNOWN`. The same name read from the record and from a comment counts once.
- **What goes out:** a known location (`STATED`); `UNKNOWN` only after a known one went out; nothing for an ID that isn't an account (such as fbs's `fb:page:<id>`). A record goes out only when it differs from the last one, or when the account's handle or name changes (`analysis.accounts`, D-092). `provenance.analysis_version` counts the records sent for the account (keep the highest); `event_id` is `<account_id>:<version>`.
- **Facebook codes** (since 25 Dec): the place a name states is kept under the person's handle, for the audience mix, and not at all for a code without a handle. No record goes out for either, since a record names an account. **Records sent for codes before stay as they are**; withdrawing them needs the owner's yes. Only an erasure still sends their tombstone.
- **`analysis.location.publish`:** `all` (the default, the owner's choice of 21 Dec: every account with a known location, private people included) or `public`: only accounts with a record of their own on `content.account.v1` (the pages, channels and monitored accounts whose profiles the collectors read). Under `public`, an account known only by its name that went out before is withdrawn by a tombstone, and goes out once a record of its own arrives.
- **Erasure (D-098):** an erased account's observations and location are deleted, a tombstone follows a record that went out, and what was sent is forgotten. Its later records and names are not stored.
- **Off again:** `false` stops reading and publishing; what was kept stays. Display names of items stored before it was turned on are not read again.
- **After a change of the rules or the place lists** (as in January 2027: handles, phone numbers written the local way, more districts), only what arrives afterwards is read with them. To read the account records of the last 7 days again, free of charge, give `analysis.location.consumer_group` a new name, such as `analysis-location-2`: a new group starts at the topic's beginning, and `content.account.v1` keeps 7 days (the platform's setting). Older records come from the platform's ClickHouse (next point), or with the collectors' next one. A record read again with the same version is stored again. Changed places go out as new records; a record that says less than before can also take a place back. Names and handles in posts and comments aren't read again: they come with the account's next one. Leave the new name in place: going back to the old one reads only what came since.
- **Every account's newest record once more** (off by default): `analysis.location.reread: 1`. The rollup role reads the table `accounts` in the platform's ClickHouse, platform by platform, and what the accounts state is stored as if it had just arrived. A number runs once; the next number reads all again.
  - **It needs** `clickhouse.secret` with a login that may read `accounts` (`GRANT SELECT`, only that table). Without the login or the right it reads nothing, says so once an hour (`analysis: the accounts' records aren't read from ClickHouse`) and begins by itself once it may.
  - **Limits:** at most 200 million rows an hour, 20,000 accounts a question, within the login's 60 seconds and 2 GB. Together with the comments' check (up to 600 million) that stays under the login's 1 billion. It goes on where it stopped after a restart.
  - **Which record counts:** the newest whole one; a partial one (an Instagram commenter's handle and name) only for an account without a whole one. A partial record never takes a place back, and one that states nothing leaves no row. A record older than what is stored here is left out.
  - **How far it is:** `analysis.location_rereads` (one row per number), and the log line `analysis: accounts' records read from ClickHouse` (counts only). Every whole record stored is decided again, so `sb_analysis_location_decide_pending` rises for a while; only places that change go out.
- **Watch:** `sb_analysis_location_records_total{outcome}` (read, stored, undecodable; the reading from ClickHouse included), `sb_analysis_location_decided_total{outcome}` (known, unknown, changed), `sb_analysis_location_published_total{outcome}` (record, tombstone, unchanged), `sb_analysis_location_decide_pending` and `sb_analysis_location_publish_queue` (both should stay near 0), `sb_analysis_published_total{topic="analysis.account_location.v1"}`; the log lines `analysis: account locations decided` and `analysis: account locations published` (counts only).

### Are the places right? A person's check

200 accounts, drawn at random over the four platforms: half by the signs added in January 2027, half by those from before. Of each sign at least 8, where there are as many. Only accounts with a whole record are drawn, so no commenters. **At least 95 in 100 should be right, for each kind of sign too**, so that a weak one can go without the others.

**1. Get the page,** from a computer with the server's SSH key. It needs `clickhouse.secret` as above. Only the page goes to standard output; the counts beside it name nobody.

```bash
ssh root@SERVER "k3s kubectl -n analysis exec deploy/<release>-analysis -- sb-analysis places sheet" > places.html
```

- **Only some signs:** `places sheet --signs handle,flag,domain --cards 240 --few 80`. To tell 95 right of 100 from 85, a sign needs about 60 cards with a clear answer, and about half of the first check's were "can't tell".
- The counts beside the page also say how many accounts have a country from their platform that our list doesn't know, and name those that came at least five times: add their spelling to `configs/analysis/countries.yaml`.
- It goes through all accounts once, at most 200 million rows an hour (`--rows-per-hour`), and waits when they are used up. Don't run it beside `location.reread`: both use the same login.
- **The page holds account details** (names, bios, phone numbers). Keep it on that computer, out of git and chats and off GitHub, and delete it when the marks are sent.
- It loads nothing from outside, but a link to each account's page opens the platform in a new tab. On an iPhone, open the file in a browser.

**2. Somebody who reads Iraqi Arabic** says of each account whether the place is right, wrong, or can't be told. Every tap is saved, so the page can be closed and gone on with.

**3. The marks:** the page ends with one line of numbers, nothing of the accounts. It can be sent in a chat.

```bash
sb-analysis places score 'places-1 handle=1243:17+1+2 bio=5210:24+0+1'
```

- For each sign: its accounts, then how many of those shown were right, wrong and not to be told. The score needs no database.
- With 8 to 25 accounts a sign, the share is rough: the range beside it says how rough. A sign just below 95 isn't proven weak; one with several wrong is.

**4. Afterwards:** a weak sign is taken out of `internal/location` or its weight lowered, and wrong names leave `configs/analysis/places.yaml`. Then the checked signs leave `Unchecked` in `internal/location/explain.go`, and the names lose their `+`.

## Comment network (D-101 L5a)

Who comments on whose posts: the network the audience mix (L5b, `analysis.audience_mix.v1`) and the estimated locations (L4) are worked out from (design note `docs/master/location-plan.md`, section 5). Counts only: nothing of a comment but its account pair and day. The master approved it on 21 Dec.
- **On:** `analysis.audience.enabled: true` (off by default). The ingest role then:
  - adds one row for every comment and reply record, whether stored and read or not (before the comment sample, D-093): the post's account (`Comment.account_id`), the commenter, and the Iraq day it was published (else when it was read). A comment read again counts once (the row's key is a 64-bit hash of its ID). No row for a post, a hidden author, the account's own comments, a deleted or redacted comment, or an erased account (or its replacement ID);
  - doesn't count a comment published more than `analysis.audience.keep_days` (35) days ago, so one read again after its row rolled up isn't counted twice;
  - every `analysis.audience.every` (1 hour), one pod at a time, moves rows older than `keep_days` into monthly totals, `batch` (50,000) rows a transaction, and measures the network's size.
- **What is kept** (migration 00038): `analysis.account_numbers` (each account's number, so rows stay small), `analysis.audience_comments` (one row per comment: key, day, post's account, commenter) and `analysis.audience_monthly` (per month, post's account and commenter: comments). Nothing is thrown away (the owner's "keep all data").
- **Facebook commenters are people, not codes** (since 25 Dec): most have a code (`pfbid...`) as their ID, another one each day.
  - A commenter with a code is kept under the hash of the handle (`fb:handle:<hash>` in `account_numbers`, our own ID: no record carries it). It is the contract's hash (v1.18.0, small letters, without dots), so `Some.One` and `someone` are one person, and an erasure finds the rows by the hash in the request. Without a handle, the row stays under the code.
  - The audience mix leaves codes out of `commenters`, the countries and the languages; `comments` stays complete. So on Facebook `commenters` is a lower limit: about 10% of the writers with a code can't be told apart.
  - Rows stored before stay under their codes. Nothing was moved or deleted, so Facebook's `commenters` starts too low and is right once those rows have left the window (`window_days`, 30).
- **Size:** about 118 bytes a comment, indexes included (measured on 2 million rows). At today's usual 2.7 million comment records a day, about 11 GB for 35 days; at the worst day seen (8.5 million), about 35 GB. The monthly totals add one row per month, post's account and commenter. The master confirmed the new server has room (21 Dec).
- **Erasure (D-098):** an erased account's rows go, both as commenter and as the post's account, with its monthly totals and its number (`comment_network` in the erasure's counts).
- **Off again:** `false` stops adding and rolling up; what was kept stays.
- **Watch:** `sb_analysis_audience_comments_total{outcome}` (counted, repeated, old), `sb_analysis_audience_rolled_total`, `sb_analysis_audience_rows{table}` (comments, monthly, accounts: Postgres's estimates) and `sb_analysis_audience_bytes` (tables and indexes); the log line `analysis: comment network rows rolled into monthly totals` (counts only).

## Audience mix (D-101 L5b)

Who comments on each account's posts, by country and by language, on `analysis.audience_mix.v1` (contracts v1.12.0; compacted, keyed by the account ID), worked out daily from the comment network above. Counts only: no commenter is named, and a value with fewer than 5 commenters is counted in `other`.
- **On:** `analysis.audience.mix.enabled: true` (off by default), with `analysis.audience.enabled` (the rows it reads). The platform creates the topic first (`configs/topics.yaml`: 3 partitions, compacted). The first full window needs `window_days` (30) days of rows after the network is switched on; before that, a mix covers only the days there are.
- **When:** every `mix.every` (5 minutes) the ingest role checks whether the window before today (Iraq time) is done; from `mix.after` (30 minutes) past midnight, it isn't, so the run starts. One pod at a time; a run goes `mix.batch` (500) accounts a transaction and carries on after a restart.
- **What:** for each account whose posts had comments in the 30 Iraq days before today:
  - `comments` (each comment once, read or not) and distinct `commenters`;
  - `countries`: commenters by their stated location (L1), as shares of `commenters_located`. Estimated locations join with L4, which leaves out the page itself;
  - `languages`: commenters by their main language: the one most of their comments in the window are in, on any page. Values: an Arabic dialect (iraqi, gulf, levantine, egyptian, msa), other_arabic, `ar` (Arabic whose dialect isn't known), another language's code (ckb, kmr, en, tr, fa) or other. They are shares of `commenters_with_language`.
    - With the local detector on (`analysis.dialect`, below), it comes from every comment's label: the detector's most common value, except that the AI's dialect wins over a plain `ar`. A commenter without labelled rows in the window keeps the AI's value. Texts without words don't count.
    - Without it, only the comments the AI read count, so `commenters_with_language` stays small while the AI budget is small.
- **Only changes go out:** a record the same as the day before isn't sent again, so `window_end` is the window it was worked out for. An account with no comments in a finished window gets a tombstone; its version is kept, so an event ID (`<account>:<version>`) is never used twice. IDs that aren't accounts are skipped.
- **What is kept** (migration 00039): `analysis.audience_mix_runs` (one row per window: how far it got, when it finished), `analysis.audience_languages` (each commenter's main language, rebuilt each run; unlogged) and `analysis.audience_mix_published` (what each account last went out as).
- **Erasure (D-098):** an erased account's mix is withdrawn at once (a tombstone, `audience_mix` in the erasure's counts) and what was sent is forgotten. An erased commenter's rows are gone from the network, so the next day's mixes leave them out.
- **Run a window again:** delete its row in `analysis.audience_mix_runs` (with the master's approval: no ad-hoc SQL on production otherwise); only the accounts whose mix changed go out again.
- **Off again:** `false` stops the runs; the last records stay on the topic.
- **Watch:** `sb_analysis_audience_mix_total{outcome}` (record, unchanged, tombstone, skipped), `sb_analysis_audience_mix_window_end_seconds` (the last finished window's end: it should move once a day, shortly after `after` past midnight), `sb_analysis_published_total{topic="analysis.audience_mix.v1"}`; the log line `analysis: audience mixes worked out` (counts only).

## Dialect detector (D-101 L2)

A local detector of each text's language and Arabic dialect, so every comment can have one without the AI (L2b, below, labels them at ingest). Languages come from script and letters (Sorani, Kurmanji, Persian, Turkish, English, Arabizi); Arabic dialects (iraqi, gulf, levantine, egyptian, msa, other_arabic) from a small classifier trained on the AI's own labels.
- **Training:** `sb-analysis dialect train`, run as the chart's Job (`dialectTrain`, off), never by hand. It reads the platform's ClickHouse with analysis's own login, from the Secret `clickhouse-ro` (keys `CLICKHOUSE_HOST`, `_PORT`, `_SECURE`, `_DATABASE`, `_USER`, `_PASSWORD`; the host is read from the Secret, never written down):
  - the labels: each post's or comment's latest analysis observed in the last `--days` (90) days (`item_analysis`, audits and refusals left out), the Arabic ones with a dialect;
  - then their texts (`comments`, or `posts` with `--kinds comment,post`): one read per kind, platform and month, only `platform`, `id`, `version` and `text`, filtered by the labelled IDs (sent with the query); an item's text is looked for in the month of its analysis, then the month before. The text the AI read (its `content_version`) is taken when there.
  - Each query stays within the login's caps (2 threads, 4 GB, 600 s) and is refused by ClickHouse past the rows it may read.
- **Rows read:** `analysis_ro` may read 18M rows an hour. A read of one month's comments reads most of that month's rows for the platform (IDs scatter across the table's order), so a run reads about the labels' table in the window plus each month's comments.
  - `--estimate` prints that figure from ClickHouse's index, reading nothing: run it first (the chart's default args).
  - `--max-rows-read` (15M) caps the run: it stops before reading any text when the plan is over it.
  - `--rows-per-hour` (15M) paces it: the run waits rather than read more than that in any hour, so a larger run takes hours instead of a higher quota (or the master raises the quota for the run window and sets it back after).
- **What is kept:** each model in `analysis.dialect_models` (migration 00040), never deleted: the classifier (n-gram hashes in 2^22 buckets with each dialect's weights, no text, word or ID), the window and kinds read, texts per dialect, the rows read and the evaluation. `sb-analysis dialect models` lists them. `--dry-run` trains and measures without keeping.
- **Accuracy is agreement with the AI's labels, not with people:** about 5% of items (by ID) set the model's confidence scale and another 5% measure it; duplicates (the same letters) are dropped first so a copied comment can't be in both. The run prints, per dialect, how many the AI and the model gave and agreed on, and for each minimum confidence the share covered and the agreement.
- **A run:** set `dialectTrain.enabled: true`, a new `dialectTrain.run` (the Job's name; a finished Job is kept, never changed or pruned, and Argo ignores it once it leaves the chart) and `args` (e.g. `["--days", "90", "--estimate"]`, then without `--estimate`). Memory: about 120 MB for the counts plus the held-out texts; the Job's limit is 1Gi. A failed run isn't retried by itself (it would read its rows again).
- **Logs (counts only):** `dialect-train: labels read` (items by dialect, rows read), `texts to read` (reads, rows estimate), `texts read` (per kind, platform and month: asked, found, rows read), `waiting for the hourly read allowance`, `texts taken`, `done` (model ID, agreement, rows read). Never a text, an ID or an account.

### Labels at ingest (L2b)

- **On:** `analysis.dialect.enabled: true` (off by default), with `analysis.audience.enabled` (the rows it labels).
- **What:** every comment record, stored or not, gets its text's label on its row in the comment network (`analysis.audience_comments.lang`). Only the label is kept, never the text. The label is one of:
  - an Arabic dialect, when the model's confidence is at least `min_confidence` (0.6);
  - `ar`, for Arabic whose dialect isn't known, and for Arabizi;
  - ckb, kmr, fa, tr, en or other, from the letters;
  - none (0), for a text with no words (emoji, a link).
- **The model:** `analysis.dialect.model_id`, an ID from `sb-analysis dialect models`. It is chosen by a reviewed change, with `min_confidence` picked from that model's evaluation (coverage and agreement at each threshold). A newly trained model never goes live on its own.
  - 0 means no model: languages by their letters, Arabic as `ar`. That already gives Kurdish, Persian, Turkish and English commenters a language.
  - The ingest role loads the model once, at start. A model that is missing, unreadable or over `max_model_mib` (128) isn't loaded: the rows are labelled without one, and the log says why (`analysis: dialect model not found`, `... over analysis.dialect.max_model_mib`, `... unreadable`). A database error stops the role, so a restart tries again.
  - Memory: about 28 bytes a kept n-gram, so at most 128 MiB for a model of 2^22 buckets, and twice that while it loads. The production overlay gives the `analysis` pod (one replica, the only one that loads it) 128 MiB more requested and 256 MiB more allowed for it.
- **Cost:** no AI spend; about 40 µs of CPU a comment.
- **Old rows:** a row counted before the detector gets a label when its comment is read again; otherwise it stays without one (its text wasn't kept). The audience mix's window fills with labels over `window_days`.
- **What is kept** (migration 00041):
  - `analysis.language_values`: the label numbers, never changed or reused;
  - the `lang` column;
  - `analysis.audience_languages_monthly`: when rows roll into monthly totals, their labels roll into counts per commenter, month and label.
  - Erasure deletes an erased account's labels with its rows and its monthly counts.
- **Off again:** `false` stops labelling. The labels kept stay, and the audience mix goes on using them while they are in its window.
- **Watch:** `sb_analysis_dialect_labels_total{value}` (labels by value: their mix should look like the AI's), `sb_analysis_dialect_filled_total`, `sb_analysis_dialect_label_seconds_total` (divided by the labels: the time a label), `sb_analysis_dialect_model_id` (should be the configured `model_id` after a rollout; 0 means no model) and `sb_analysis_dialect_model_bytes`; the log line `analysis: dialect model loaded` (model ID, buckets, bytes).

## Client sources

Each portal organisation's pages (`portal.client_sources.v1`, contracts v1.13.0, owner D-102). Every page an organisation lists is a source: its own pages and the pages it watches. The role (own or watched) is stored only and changes nothing.

- **On:** `analysis.client_sources.enabled: true` (off by default). The ingest role reads the topic in its own consumer group (`analysis-client-sources`), from the start.
- **What a record does:** it replaces the organisation's whole set, in one transaction, and the offset is committed after.
  - Every record is stored: `analysis.portal_clients` (the record held) and `analysis.portal_sources` (account IDs and roles).
  - A page dropped from a set keeps its row, marked removed, and stops counting. Listed again, it counts again.
  - `closed` closes the organisation: none of its pages count, and every row is kept.
  - A record held already changes nothing.
- **Apply:** `analysis.client_sources.apply` (off at first; the owner turns it on).
  - On: the held sets count. Their pages are copied into `analysis.client_sources` (`managed_by = 'portal'`), which drives the hot tier, the comments always read, alerts, the faces scope and the stats. A Facebook account counts under both of its IDs (`fb:account:<id>` and fbs's `fb:page:<id>`).
  - Off: the portal's rows there are removed; the sets are kept.
  - The switch is read at start: when it turned since the last start, every organisation's set is applied or removed again, and each is acknowledged again (`sb_analysis_client_sources_syncs_total`, log line `client sources: apply switch synced`).
  - Our team's own rows (`sb-analysis sources monitor`) are never touched. Monitoring a page the portal copied makes the row our team's.
- **The answer:** each record is answered on `analysis.client_sources_applied.v1` (keyed by the organisation's ID, counts only): the record held, its state (STORED while apply is off, APPLIED, or CLOSED), the latest record passed over, the pages that count and the erased accounts left out. The portal widens an organisation's scope only on APPLIED with its latest record.
- **Bad records:** a record that fails the contract is passed over, never a stop. The organisation's last good set stays, and the answer names the record (`rejected_event_id`). A record with no readable organisation or event ID can't be answered: it is only counted (`unanswered`).
- **Erasure:** an erased account is never stored under its own ID. In a new record it is left out (counted in `left_out`). When an erasure arrives later, the organisation's row takes the replacement ID and is marked removed (or goes, where the set holds the replacement already), the set is applied again, and the organisation is acknowledged.
- **Never:** no names, no logins. A set never makes a per-organisation agent login (`sb-analysis agent-role`) unless the owner decides: such a login would see every item from the organisation's sources, outside the portal's rules. Logs carry organisation IDs, event IDs and counts, never an account.
- **Delay:** a record is stored a second or two after Kafka takes it. The hot tier re-reads sources every minute (`analysis.urgent.refresh`).
- **Watch:** `sb_analysis_client_sources_records_total{outcome}` (stored, applied, closed, repeated, invalid, unanswered) and `sb_analysis_client_sources_behind` (records not yet stored). Alerts: `AnalysisClientSourcesBehind` (behind for 10 minutes: check the logs for `client sources: batch failed`) and `AnalysisClientSourcesInvalid` (tell the client service).
- **Topics:** the platform makes them; we never create topics. `portal.client_sources.v1` (read) and `analysis.client_sources_applied.v1` (write), both compacted.
- **What the sets would cost (D-102):** `sb-analysis client-sources report [--days 30] [--cost-days 7]`, or the chart's Job (`clientSourcesReport.enabled: true` with a new `clientSourcesReport.run` for each run; off by default). Read-only, Postgres alone, counts only: never a page ID.
  - Per organisation (by its ID) and in total (a page listed by several organisations counts once): the pages listed now, those with no collection yet, those with a comment on the days covered, those our team monitors already (`ours`), and comments and posts a day.
  - **No collection yet:** pages with nothing in our data at all: no item stored and no comment network row, ever kept. Most likely no collector collects them yet, so their 0 posts and comments say nothing about how busy they are.
  - The pages counted are those listed now (not marked removed, organisation not closed), whether `apply` is on or not.
  - Posts are those stored, over the last `--days` whole days in `analysis.timezone` (today left out). A Facebook page counts under both of its IDs.
  - Comments come from the comment network (`analysis.audience_comments`: every comment collected, read or not), averaged only over the whole days of the window the network covers:
    - from the first whole day after it started recording (`analysis.audience_since`, set by the ingest role with its first rows, migration 00044), and not before its oldest day still kept (`analysis.audience.keep_days`, 35 by default; older rows are rolled into months);
    - the report prints "comments over N of the 30 days"; with no whole day covered it prints "not yet measured", shows `n/a`, and labels the cost "posts only";
    - a network turned on before migration 00044 counts from when this version first adds rows: later than it really started, so the days covered are undercounted, never overcounted;
    - the report can't see a gap if `analysis.audience.enabled` was turned off for a while after it started: those days count as covered, with few comments.
  - The estimated AI cost a day is at real-time prices: comments a day × the cost of a comment + posts a day × the cost of a post.
    - A route's cost per item (`comment`, `post`, `escalation`) is measured over the last `--cost-days` days of provider requests (done, priced, not a fallback provider's): the real-time requests' cost over their items, else twice the batch figure (no batch discount), else 0 (`basis: none`: nothing measured yet, so the estimate is low).
    - The cost of a comment or a post adds the share of comment and post items also sent to escalation, times escalation's cost per item.
    - Images and videos are not counted: their cost depends on how many media a page posts, not on its comments.
  - The totals are also refreshed daily in the ingest role while `analysis.client_sources.enabled` is on, at start and then every 24 hours, with the same rule: `sb_analysis_client_sources_pages`, `sb_analysis_client_sources_comment_days` (the whole days covered), `sb_analysis_client_sources_comments_per_day` (NaN while no day is covered) and `sb_analysis_client_sources_est_usd_per_day` (posts only while no day is covered). Every ingest pod counts the same totals: use `max()`, not `sum()`.
  - **Reading the figures without cluster access:** the report Job and the daily refresh log one JSON line, counts only (`analysis: client sources report` and `analysis: the portal's organisation sets counted`), readable in Loki: `pages`, `no_collection_yet`, `ours`, `posts_per_day`, `comment_days`, then either `with_comments`, `comments_per_day` and `est_usd_per_day`, or `comments: not yet measured` and `est_usd_per_day_posts_only`; and each route's `usd_per_<route>` and `<route>_basis`.

## Tracked brands

The brands the portal follows, one record each with its names (`portal.tracked_brands.v1`, contracts v1.17.0). Each is tied to an entity of our registry and answered with the entity's ID on `analysis.tracked_brand_entities.v1`, so the portal finds the brand in the readings. It decides nothing about which comments are read (that is [Tracked names](#tracked-names)), and it costs nothing.

- **Off by default:** `analysis.tracked_brands.enabled` (consumer group `analysis.tracked_brands.consumer_group`, default `analysis-tracked-brands`). Turn it on once the platform has both topics. The ingest role reads the first from its start; migration 00055.
- **What the code decides:**

| The brand's name or English name | Answer |
|---|---|
| is one entity's own name (a brand, product, organisation or media outlet; the four count as one) | linked to it |
| is nobody's, and none of its other spellings is an entity's either | linked to a new entity, whose ID is made from its English name (`al-reef`; from an Arabic name alone, `brand-` and 8 characters) |
| fits several entities, only a generic name ("زين"), a place or a person; or only another spelling fits | under review: our team decides |
| (the record fails the contract, and no good one is held) | refused, `INVALID` |

- **Our team decides about the rest** (alert `AnalysisTrackedBrandsReview`). Look, in a terminal: the names are printed nowhere else, because all brands together show who the clients are.

```bash
kubectl -n analysis exec -it deploy/<release>-analysis -- sb-analysis entities brands --state under_review --show
```

  Then one of these. `--new` makes an entity of its own; `--refuse` means a person or a place, no brand.

```bash
kubectl -n analysis exec -it deploy/<release>-analysis -- sb-analysis entities brand --ref <reference> --entity-id <id>
```

```bash
kubectl -n analysis exec -it deploy/<release>-analysis -- sb-analysis entities brand --ref <reference> --new
```

```bash
kubectl -n analysis exec -it deploy/<release>-analysis -- sb-analysis entities brand --ref <reference> --refuse
```

  - **Never put a reference and an entity ID together** in a log, a job's file or a chat: the ID is usually the name.
  - A link our team made stays, whatever the portal sends later. A refusal stays while the brand's names do.
- **Its other spellings** work from the next minute on: a reading that names one gets the entity's ID. They never take a name that is another entity's, make no comment urgent or tracked, and leave no tagged person's name unhidden.
- **Merging two entities** (`entities merge`) answers every brand of either again, with the old ID as a former one, and looks again at those under review.
- **When a brand leaves** (a tombstone): its row goes, the spellings known only from it, and its answer (a tombstone too). An entity made for it goes as well, unless a reading, a client or another brand has it; then it stays as a public brand like any other.
- **An entity made from here** isn't shown to the model that reviews new names until a reading names it.
- **No name in a log or a metric:** the log has the brand's random reference and the record's event ID.
- **Without `--show`,** `sb-analysis entities brands` lists references, states and dates only.

**Alerts**
- `AnalysisTrackedBrandsReview`: brands wait for our team. Until then they have no entity ID.
- `AnalysisTrackedBrandsBehind`: a record has waited 10 minutes. Check the logs for `tracked brands: batch failed`.
- `AnalysisTrackedBrandsInvalid`: a record failed the contract. Tell the client service.

## Tracked names

The names the portal's organisations follow, their brands and competitors, as one list (`portal.tracked_names.v1`, contracts v1.16.0, owner D-112). A comment that holds one is to be read, not only our sample. Two switches, both off by default:

| Setting (`analysis.tracked_names`) | Default | What it does |
|---|---|---|
| `enabled` | false | The list is stored, comments are counted by it and each name is judged. Nothing is read, so it costs nothing. Turn it on once the topic is there; the platform makes the topic, we never create topics. |
| `apply` | false | Comments that hold a name are read (reason `brand`). **The owner turns it on**, with the report's figures. |
| `daily_limit` | 20000 | At most this many comments a day are read only for a name |
| `held_days` | 30 | How far back comments held unread are read. 0: none of them, only what comes in from now on |
| `release`, `hold_back` | none | A person's choice about one name, as `<event_id>/<place>` |
| `consumer_group` | `analysis-tracked-names` | |

To stop the reading, turn `apply` off and leave `enabled` on: the counts go on, what waited for its turn goes off the list at the next start, and the held comments are searched again once it is back on (not with `held_days: 0`). Its budget is the comments' own: the daily cap and the comment route's cap hold as before.

**The set**
- **Each record is the whole list** and replaces the one before. One that isn't newer, fails the contract or has no value is passed over, and the last good set stays.
- **A name that leaves the list loses its text at once** in our database (`analysis.tracked_names`); its counts stay under a number. The contract asks for this: all names together show who the clients are. A backup of our Postgres holds the names of its day.
- **No name is in a log, a metric, a prompt, an agent view or a report.** A name is its place in the record's list, counted from 0, with the record's `event_id`. The portal's staff can look up which name that is.
- **A new set is looked for** within half a minute of being stored.

**How a name is found:** the contract's own rule (`contracts.NameIndex`), which the portal uses too. Whole words, next to each other, however they are written in Arabic; about 0.01 ms a comment, whatever the number of names.

**Whether a name is read** (judged every 5 minutes; the report shows it)

| State | Read | When |
|---|---|---|
| `new` | no | Fewer than 10,000 comments counted: too few to judge it. Its comments wait, they aren't lost. |
| `trial` | yes | In at most 1% of all comments, not 7 whole days counted yet |
| `over` | **no** | In more than 1% of all comments before it passed: most likely an everyday word. It is judged on, and read once its last 7 days are at or under 1%. |
| `passed` | yes | 7 whole days at or under 1%. **Never held back by itself after that:** a brand in a crisis stays read, and an alert says so. |
| `released`, `held` | yes, no | A person's choice, before all of the above |

- **To release a name or hold it back,** take the `event_id` and the place from the log or the report and add `<event_id>/<place>` to `release` or `hold_back`; never the name. The choice stays with that name when a newer list moves it. Taken out again, the name is judged by its counts.
- **A name that leaves the list and comes back is a new name:** judged again, and a choice about it has to be made again. If the portal sends an empty list by mistake, that goes for all of them (alert `AnalysisTrackedNamesSuspicious`).

**In what order comments are read, with `apply` on**
1. **New ones, as they come,** at normal priority. One in our sample is read as `brand` too and takes no part of the limit.
2. **Those held unread** over the last `held_days`, newest first, at background priority like the sample: once after the switch and later for each new name. What the day's limit left over waits here too, up to 30 days, also with `held_days: 0`.
   - They leave room for the day's new ones: as many as came on the busiest of the last 7 days, for the part of the day that is left.
   - How many others wait in the queue doesn't hold them back: the day's limit does. (Until 2 January 2027 they waited while 2,000 items waited at their priority. As the sample waits there up to `batch.comments_wait`, their turn would hardly have come.)
   - They stay here until then, also with `comments.pieces.drop` on.
- **No name takes more than half of the limit while others wait.** What it has beyond that goes last.
- The limit can be passed by less than one batch of comments per ingest pod.
- Held comments need `analysis.comments.always_top` above 0. With 0, unread comments aren't stored, so only new ones can be read.

**The report:** `sb-analysis tracked-names report [--days 7] [--cost-days 7] [--limit 50]`. Read-only, counts only. On a new server no comment has been paid for yet: give a price with `--price 0.0001` (US dollars).
- **In total:** comments looked through, those with a name, those among them that nothing else has us read (`extra`), and what reading them would cost at the last days' cost of a comment.
- **By name**, those in the most comments first: its share of all comments, and `over 1%` above that (an everyday word, or a brand much talked about), or `too few comments to tell` below 10,000.
- **On the first day already:** when a new set comes, it is counted over the latest comments stored, up to 100,000.
- **Whole days only:** the day counting began is left out, and so is a name's first day.
- **Each comment counts once,** when it first comes. While `analysis.comments.always_top` is 0, unread comments aren't stored, so one sent again counts again.
- **Before anything is collected:** `--texts FILE` counts over comment texts from a file, one a line, or from standard input with `--texts -`. Which of them we would have read anyway isn't known then, except for the sample's share. From outside the cluster:

```bash
kubectl -n analysis exec -i deploy/<release>-analysis -- sb-analysis tracked-names report --texts - < comments.txt
```

- **Without cluster access:** the ingest role logs the totals at start and then every 24 hours (`analysis: tracked names report`), and sets the metrics below.

- **The switch's cost:** the report also says what is left without the names held back, about how many held comments the switch would read once (none with `held_days: 0`), and, with `apply` on, what was read today and what waits.

**Alerts**
- `AnalysisTrackedNameHeldBack`: a new name is in too many comments and isn't read. If it is a real brand, release it; if it is an everyday word, put it in `hold_back`, and the alert ends. The log line `a tracked name is held back` has its place.
- `AnalysisTrackedNameLoud`: a name that passed is in more than 1% of a day's comments. It stays read. Most likely the brand is much talked about: tell whoever looks after that client. The log line `a tracked name is in many of the day's comments` has its place.
- `AnalysisTrackedNamesLimit`: the day's limit is used up; the rest waits for the next days. Day after day: raise `daily_limit` (the owner decides, it is money), or hold back a name that is no brand.
- `AnalysisTrackedNamesBehind`: a record has waited 10 minutes. Check the logs for `tracked names: batch failed`.
- `AnalysisTrackedNamesInvalid`: a record failed the contract. Tell the client service.
- `AnalysisTrackedNamesSuspicious`: the list is empty, or lost more than half of its names (shown for a day). It is used as it is: ask the client service whether it is meant.

## Erasure

Personal data is erased from **`lifecycle.erasure.v1`** requests (contracts v1.8.0, the owner's D-098): "not delete the posts and their data, just delete the personal information". The ingest role reads the topic in its own consumer group, `analysis-erasure` (`analysis.erasure.consumer_group`; the platform grants it Read). `fb.erasure.v1` and `content.erasure.v1` requests are **recorded only, never applied** (D-098), whatever the mode.

**What happens is set by `analysis.erasure.mode`:**

| Mode | Effect |
|---|---|
| **`record`** (default; production today) | The request is stored in `analysis.erasures` (`mode = record`) and **nothing is deleted, replaced or suppressed**. A `lifecycle.erasure.v1` request waits, with its subject, until apply mode applies it. A comment the collector later publishes as `redacted` keeps its text and results (as in every mode, below). |
| `off` | The event is counted and logged, nothing else. |
| `apply` | `lifecycle.erasure.v1` requests are applied as they arrive, and those record mode kept within a minute (oldest first, 20 at a time). **Only with the hash key** (below); without it they wait. The master switches to apply once D-098 E2 is pinned and the key is set. |

**What applying an account's erasure does** (`<platform>:account:<id>`, with its `replacement_id` `<platform>:account:erased:<random>`):
- **Deleted:** its profile (handle, name, bio in `analysis.accounts`), its author flags and their correction log (`analysis.authors`, `analysis.author_overrides`), its candidates and scores (with a tombstone on the compacted topic), its profile pictures and banners, and the covers of sounds it made, which are often its profile picture (jobs, analysis, logo mentions, faces and crops; pending files are acknowledged so the collector deletes them). A person seeded from it loses the link. A sound's cover is found only when the collector names the maker (`MediaReady.account_id`); see the known limit below. No sound's title or artist is kept anywhere.
- **Kept, under the replacement ID:** its posts, comments and replies with their text as written, their analyses (every version), mentions, embeddings, queue places, media files and their analysis, faces in those files, held comments, client source lists and rollups. Where it was the source, the source name is cleared. Rollup days are worked out again.
- **An item keeps its first writer** when it is read again (since 25 Dec, migration 00061), so the erasure finds it and a later reading never puts another ID in place of the replacement. Only a replacement the collector sends takes the first writer's place. The migration keeps the IDs it replaced in `analysis.replaced_writers`; an erasure deletes the person's rows there. On Facebook the ID of most commenters is a code (`pfbid...`) that is another one a day later.
- **All the IDs of a Facebook person** (contracts v1.18.0, migration 00062): what holds for the request's ID holds for each of these, all under the one replacement. Each is suppressed for later content too.
  - **The further IDs the request brings** (`subject_aliases`, at most 5,000). fbs finds them.
  - **Every writer of ours with the person's handle.** The request brings its hash (`subject_handle_sha256`). We look in the stored accounts and in the held comments, whose writers stand nowhere else. That reads both tables in full: some seconds for each 100,000 held comments, outside the lock that ingestion waits for.
  - **Whoever comes later with the handle:** stored under the replacement at once. The new ID is erased within a minute, in case something of it (a picture) came before its name.
  - **The other writer of the same comment or post.** It has one writer, so when one reading brings the replacement and another an ID, that ID is the person's. **A stored comment or post under a replacement never gets a writer back**, whatever ID, name or handle a later reading carries.
  - **Never a page.** The handle is compared with those who wrote something, never with an account collected as a page (something here came from it, its own record was read, or a client lists it): a page can take a name that a person had. An account with the handle that others only mention loses its names; its ID isn't touched.
  - **Where they wait:** `analysis.erasure_ids`, until they are erased; then only the keyed hashes stay. `request_id` is empty while the request that belongs to a replacement hasn't been read. In the log: `other_ids`. No answer goes out while one waits.
  - **Sent again** under the same request ID with a new event ID and more IDs, a request is applied again and answered again; in `record` it waits again.
  - **Known limit:** a code without a handle that neither the request nor a second reading names isn't found: about 10% of the writers with a code have neither a handle nor a picture file name (the master, 25 Dec).
- **A post filed under the account's own number** (`fb:post:<n>` for `fb:account:<n>`; fbs until 22 Dec, 2 of 122,432 posts in November): no real post has that ID, and it names the account. The post goes, with its analysis, as fbs deletes it. The comments on it, held ones too, and its files stay, with their analysis, moved to `fb:post:erased:<random>` (the account's replacement; fbs sends the comments again under the same ID). There is no post under that ID, so a comment's missing post is normal there. What arrives later under the old ID: the post is dropped (counted as `suppressed`), the rest moves the same way. In the apply log: `account_posts`, `account_post_comments`, `account_post_media`.
- **What fbs announced itself** (`fb.media.ready.v1`) is stored under fbs's form of the ID, `fb:page:<n>`. Since 25 Dec an erasure of `fb:account:<n>` files it under that ID first, in the same transaction, so all of the above covers it; before, those files, their analysis, faces and mentions were missed. **Don't switch to `apply` on an older version.** An erased account's later file comes without a number: it is filed under the replacement fbs sends with it.
- **In flight:** a result finished after its account was erased (text, image, video, faces, a post's vector) is stored and published under the replacement. The account's own profile picture or banner gets none: its analysis and faces are dropped, and the crops already in the bucket are deleted.
- **Suppressed:** a keyed hash of its ID (HMAC-SHA256 with the hash key) is kept in `analysis.erasure_suppressions` with its replacement. Content arriving later is stored under the same replacement; a later profile, candidate, profile picture, banner or sound cover is dropped. The first replacement recorded for an account stays.
- Once applied, the request keeps the hash, not the ID (`subject_key` is cleared). Subject IDs are never logged, only request IDs and counts.

**A person's erasure** (`person:<n>`, the "erase a person" action): the faces linked to them, their person record and their possible matches are deleted, and their crops are deleted from the bucket. Their groups lose the link and open again. The media stay.

- **Everyone merged into them** (directly, or through another) goes the same way: our team decided that they are one person, and each merged record still holds a name. Each gets its own tombstone on `analysis.persons.v1`. The other way round is not followed: an erasure of a person who was merged into another takes that record only, so the portal sends the erasure for the person who is still in use (`merged_into` points there).
- **A face that staff moved to somebody else** stays, also while it is still in a group of the erased person.
- **The kept actions** (`analysis.face_actions`) stay, with what was done, when and by whom. They lose the person's name, entity and seed account, and the note of every action that concerned them (free text). An erased account's ID is taken out of them too.
- **The portal's own copy** (`portal.face_actions.v1`) is the portal's to clear: our reader passes over a record without a value.

**Applying again** changes nothing new, and finds rows a restore brought back. Requests replayed from the topic are applied again the same way.

**The answer to the portal** (`lifecycle.erasure_outcomes.v1`, contracts v1.15.0, compacted, key `<request_id>:analysis`): our staff see from it that a person's data is gone. Every request gets one, **in `apply` only**; in `record` nothing is sent, not even for a request applied by hand. No answer always means "not yet". It never holds the subject's ID or the replacement.

| Answer | When |
|---|---|
| `DONE` | Everything is finished. |
| `NOTHING_HELD` | The same, and nothing about the subject was found here. |
| `REFUSED`, `INVALID` | The record fails the contract's own checks (no order, no time, a replacement on another platform, ...). Nothing was erased. |
| `REFUSED`, `INVALID` | More than 1,000 accounts here have the handle, more than one person can: it isn't theirs alone. Nothing was erased. |
| `REFUSED`, `REPLACEMENT_TAKEN` | The replacement ID already stands for another account. Nothing was erased. |

- **What it waits for**, all of it: the rollups of the account's days (`analysis.erasure_waits`), the face records and the location that had gone out before, the crops in the bucket, and every record that was queued to be published when those were finished. A job looks every minute.
- **A refused request isn't tried again**, and its subject isn't kept. The portal sends it again, corrected, under the same request ID; then it is applied and answered anew.
- **A sound's cover whose maker nobody told us** isn't found by the request itself, and the answer is still `DONE`. TikTok's collector knows some of those makers by then and withdraws the cover (below); any other cover stays, a known limit. TikTok's covers stored before the collector's fix named the author of a post instead; migration 00047 empties that account, so erasing that author leaves another person's cover alone.
- **No answer is possible** when the record has no request ID, no subject type or no known platform, or when its request ID names the person. The warning gives the offset only.
- **Applied again** (a replay), it is answered again with the new time. `DONE` stays `DONE`, though the second pass finds nothing.
- **If Kafka refuses the answer,** it stays in the outbox and is tried again. The analysis user needs Write on the topic.
- **Stuck?** `sb-analysis erasures list` shows `waiting`. `SELECT request_id, kind, ref, since FROM analysis.erasure_waits` says for which day or record; then look at `analysis.face_crop_deletes` (the media role deletes them) and at `sb_analysis_outbox_held`. Any record that can't be sent, whatever it is about, holds the answers back.

**A sound's cover its collector withdraws** (22 Dec): when TikTok's collector erases a person, it sends a record **without a value** on `content.media.v1` for each picture that goes. The ingest role reads that topic for those records only, in its own consumer group `analysis-withdrawn-media` (`analysis.erasure.withdrawn_media`, `withdrawn_group`); every other record is skipped unread.
- **In `apply`:** if we hold the file as a sound's cover, it goes like the account's own pictures: job, analysis, logo mentions, faces and crops, and the days of its mentions are worked out again. A pending file is acknowledged.
- **In `record`:** its ID is noted (`analysis.withdrawn_media`), nothing else. Apply mode works off what was noted within a minute, only with the hash key.
- **It stays away:** the same cover announced later, or a result still on its way, is dropped.
- **Anything else we hold under that ID** (a profile picture, a post's picture) isn't touched: the erasure request decides about those.
- **The answer to the portal doesn't wait for it:** the record names no request, so a cover can go a little after our `DONE`.
- **After restoring an old database,** set this group back to the topic's start too. The topic keeps 7 days (check the platform's setting); older withdrawals have to be sent again by the collector.

**Hash key:** `ANALYSIS_ERASURE_HASH_KEY`, 64 hex characters (32 bytes, decoded as hex) derived by the platform from its seed, so it never changes and comes back with the seed after a restore (platform PR #256), in the analysis namespace's `platform-credentials` (the chart reads it into `SB_ANALYSIS_ANALYSIS__ERASURE__HASH_KEY`; key name `erasure.hashKey`). Never printed or logged. Record mode works without it; apply refuses without it, and the requests wait (`sb_analysis_erasures_pending` and an error log each minute).

**Metrics:** `sb_analysis_erasures_total{subject}` (`account` and `person` from `lifecycle.erasure.v1`; `author` and `source` from `fb.erasure.v1`; `invalid` counts records that aren't a valid personal-data erasure: skipped, with a warning naming the offset; `refused`: its replacement ID is taken, or its handle is more accounts' than one person can have), `sb_analysis_erasures_pending` (requests waiting, also applied ones that found another ID of the person since, and replacements that content came back under whose request hasn't been read), `sb_analysis_erasure_answers_total{result}` (`done`, `nothing_held`, `refused_invalid`, `refused_replacement_taken`), `sb_analysis_erasure_answers_waiting` (finished or refused, answer not out yet), `sb_analysis_erasure_replaced_total{kind}` (later records naming an erased account, and text results that were in flight: `items` stored under its replacement; `pictures`, `profiles` and `candidates` dropped), `sb_analysis_withdrawn_media_total{outcome}` (`noted`: a new ID; `erased`: a sound's cover we held; `invalid`: its key isn't a media ID, passed over).

**Alerts:** `AnalysisErasureUnanswered` (an answer waits for 6 hours) and `AnalysisErasureRefused` (a request was refused: the person's data stays until it is sent again).

**A post read again under its real ID (no erasure):** fbs sends such a post again under its real ID, with its comments, and a tombstone for `fb:post:<n>`. When the real one arrives, the stored post takes its ID, with its analysis, comments (held ones too) and files; nothing is deleted, and it is analysed again only if its text changed. The results that named the old ID are published again with the next version.
- **How it is recognised:** the same page, the same creation time, and the same text or a media file in common. If the text was edited meanwhile and no file matches, both stay, and the post counts twice until its account is erased.
- **Comments sent again under another post** move there, even as the same reading.
- **Counted** in `sb_analysis_items_ingested_total{outcome="refiled"}` (posts) and `{outcome="moved"}` (comments).

**Tombstones on the input topics:** a record with no value on `content.post.v1`, `content.comment.v1`, `content.metrics.v1` or `content.account.v1` says the collector withdrew that key: fbs sends them for an erased account, and for `fb:post:<n>` when a post is read again under its real ID. They are skipped and counted in `sb_analysis_tombstones_skipped_total{topic}`; nothing is deleted for them.

**Commands:**
- `sb-analysis erasures list`: the requests received, their mode, whether they were applied, and the answer sent (no subject IDs).
- `sb-analysis erasures apply --request <id> --yes-delete`: applies one waiting `lifecycle.erasure.v1` request, **on the owner's written order only**, whatever the mode. It needs the hash key and can't be undone. `fb.erasure.v1` requests are refused. On the pilot: `make analysis-cmd ARGS='erasures apply --request <id> --yes-delete'`.

**Published again (D-098 E2), in the same transaction as the erasure:**
- **`analysis.result.v1`:** each contract item the erasure rewrote is published again under the replacement, without the account's names, with the next `analysis_version` (consumers keep the highest). Its current analysis is kept as a new stored version, a copy, so the stored and published numbers stay the same; the earlier one stays, no longer current, and the entity mentions move to the new one. fbs's own items aren't published, as before.
- **`analysis.media.v1`:** the analyses of the account's files, and of files in the items it rewrote, are published again with their next version. (Since E2 a file analysed again also gets the next version; it was always 1.)
- **Dropped from the outbox:** records still waiting for those items and files, for its pictures and banners, its author flags and its candidate scores (a published score gets a tombstone, above).
- **`analysis.author.v1`:** nothing more is sent for the account (not compacted, so no tombstone; a record already published leaves with the topic's retention). Flags of a replacement ID are never sent.
- A replay changes no row, so publishes nothing again. Counts are in the apply log: `republished_results`, `republished_media`.

**Redactions (owner D-098, the master 20 Dec):** a comment the collector publishes as `redacted` keeps its stored text, media and results, held or not, **whatever the mode**; a blank text never replaces the stored one. It is still counted as `redacted` (`sb_analysis_items_ingested_total{outcome="redacted"}`). fbs's comments carry no author name, handle or picture here (only a hashed key), so there is nothing else to clear. fbs will republish under a replacement ID instead, so redactions should be rare.

## Entities: brand list and review

- **Import the owner's brand list** (same format as `configs/analysis/entities.seed.yaml`): `sb-analysis entities import --file brands.yaml`.
  - An Arabic name that is also an everyday word or a person's name ("كريم", "بلي") goes under `ambiguous` as well. It is then only a hint, and the model decides from the context.
  - The built-in list is loaded by itself only into an empty database. After a change to it, `sb-analysis entities import` without `--file` brings the change in; brands added since stay.
- **A client's ID is its portal organisation ID** (the master, 21 Dec): every organisation's client here (`analysis.clients.client_id`, as given to `agent-role --client`, `entities track --client` and `sources monitor --client`) uses the portal's organisation ID. The portal sends that ID as a face action's `actor_entity_id` and compares it directly with `defined_by_entity_id` and `link_entity_id`, so any other ID breaks the faces' organisation checks.
- **Track a client's brands:** `sb-analysis entities track --client acme --entity-id asiacell --role own` (own, competitor, watch). Tracked entities make items urgent (real-time lane) and eligible for escalation.
- **New entities are added automatically** (`analysis.entities.auto`): every 6 hours the curation model decides the names seen 5+ times (merge a spelling, approve a new entity, reject a private person or generic word). Run it now with `sb-analysis entities curate`. Decisions record who made them (`entity_candidates.resolved_by`).
  - **Never two entities of one name** (since 26 Dec). The model is shown the known entities that look like the new word, and an Arabic word never looks like an English name. So what it would add as new is compared by its English name too: if entities look like it that the model wasn't shown, it is asked once more about those (at most one more request a run). What is known by the same ID or the same name, and is of the same sort, becomes a spelling of the known one. An entity that had only an English name gets its Arabic one with that. What a person accepts is done as said.
- **Review names yourself** (optional): `sb-analysis entities review --min-seen 5`, then for each candidate:
  - **accept:** `sb-analysis entities resolve --norm <norm> --type brand --action accept --entity-id new-id --name "Name"`;
  - **merge into an existing entity:** `--action merge --entity-id asiacell`;
  - **reject:** `--action reject`.
  Earlier mentions are re-linked and rollups rebuilt.
- **Merge duplicates:** `sb-analysis entities merge --from old-id --into kept-id`. The portal's [brands](#tracked-brands) follow.
- **Do names without an ID stand in their text?** The portal ties such an entry to a client's brand by its name (`contracts.NameIndex`), so a name the model wrote differently finds none. Counts only, never a name:

  ```bash
  ssh root@SERVER "k3s kubectl -n analysis exec deploy/<release>-analysis -- sb-analysis entities names --days 7"
  ```

  - It takes the newest 50,000 at most (`--limit`), for brands, products, organisations and media outlets. It looks each one up by its key and changes nothing.
  - **In the text** is what the portal can tie. **The page's** is the page's own name ("شبكتكم" under a brand's post); **in the post above** is the post a comment answers.
  - **Latin, text isn't:** most likely translated. **Written differently:** tidied, shortened or completed. If these two are many, the instruction to the model ("name as written") needs to be stricter.
- **People policy:** public figures only, always reviewed. Private persons are never stored.

## Reports over the platform's archive

The platform's ClickHouse holds what our own database doesn't, such as November 2026 (its readings can be taken over: [Past readings](#past-readings)). Two reports can count over an even sample of it, with the read-only login of the Secret `clickhouse-ro`. Read-only, counts only: no name and no text is printed.

| Report | The same over our own database | Takes |
|---|---|---|
| `tracked-names`: what reading the comments that hold a portal's name would cost | [Tracked names](#tracked-names) | 1 comment in 100 |
| `entity-names`: do names without an entity ID stand in their text? | [Entities](#entities-brand-list-and-review) | 1 reading in 20 |

- **As a Job:** a reviewed change in the platform's settings. Each run gets a new `run`; the Job stays, and its log has the counts.

```yaml
archiveReport.enabled: "true"
archiveReport.run: "1"
archiveReport.report: entity-names   # or tracked-names
```

- **`archiveReport.args`** (the whole list, when changed): `--from` and `--until` (days in UTC, the last not included), `--sample` (one in this many) and `--rows` (the most rows it may read). For `tracked-names` on a new server add `--price`, what one comment costs to read in US dollars (0.000046 was measured on 23 December).
- **One report an hour.** The login may read 18 million rows an hour, and November alone has 28 million comments. A report reads at most 12 million rows (`entity-names`) or 5 million (`tracked-names`), and never beside the dialect training.
- **`too many rows to read`:** it stopped before that read. Raise `--sample` to take fewer, or `--rows`.
- **How sure the figures are:** the sample takes whole blocks spread evenly over the table, and neighbours are often comments under the same post. A share of a few percent is good to about a tenth of itself; a name in fewer than about 100 comments of the sample is only a rough figure.
- **`tracked-names` reads the names from our Postgres,** so the portal must have sent them.

## Past readings

Our database began empty on 23 December 2026. The AI had read about 3.2 million posts and comments in November, and the platform's ClickHouse has every one of those readings. When such an item is collected again it would be read, and paid for, a second time. With `analysis.past_readings` it takes its old reading instead (since 26 Dec; migration 00072; off by default).

- **Which:** the item has the same ID and the same input hash (its text and its pictures' IDs), the reading was made with today's questions (`prompt_version` and `schema_version`) and by a model that one of the text routes uses today, and the item waits to be read for the first time. Any other is read as before.
- **What it costs:** nothing at the AI. The reading isn't published again, as ClickHouse has it. Its text gets a vector like any other's, behind the new ones.

**1. Copy them, once.** The Job of [the archive's reports](#reports-over-the-platforms-archive), outside the busy hours and not in the same hour as another job on ClickHouse:

```yaml
archiveReport.enabled: "true"
archiveReport.run: "2"                       # a new value for each run
archiveReport.report: past-readings
archiveReport.activeDeadlineSeconds: "14400"
```

- It reads November in steps of about 30,000 rows with a second between them, and at most 9 million rows in any hour (`--rows-per-hour`), half of the login's 18 million: it waits rather than go over. `--dry-run` counts and keeps nothing.
- **It leaves out:** readings with older questions or by a model not in use today; refused ones; and those that name or matched `careem` or `baly` (`--leave-out`), as until 22 December the everyday words "كريم" and "بلي" were taken for the two delivery apps.
- **Its log ends with the counts:** kept, left out by reason, and how many topics our list never had. A reading keeps such a topic.
- **Disk:** about 1 GB for a million readings, so about 3 GB for all, in `analysis.past_readings`. They stay after they are taken.
- **Stopped half way:** run it again. It goes over all of them and changes nothing about those already kept.

**2. `analysis.past_readings.enabled: true`** only counts: every `sweep_every` (30 minutes) it goes through all that waits, and `sb_analysis_past_readings_waiting{kind,reading}` says for how many there is a reading to take (`same`), one of another text (`changed`), one with other questions or another model (`other`), or none.

**3. Bring the names back, before anything is taken.** Our list of brands, people and places began again from the file on 23 December, and the curation gives an ID to at most 100 new names a run. So most names of November's readings aren't on it: on the same posts the readings since then carry 44% fewer names with an ID (the platform's count of 26 Dec). The readings themselves say which entities November knew:

```bash
kubectl exec deploy/<release>-analysis -- sb-analysis past-readings names
```

It changes nothing and prints counts only, never a name: per group how many entities, and how often November's readings and our own since name them. Then, with `--apply`:

- **Not known today:** it comes back with its ID and its names. `created_at` is when November first had it, and its names' source is `archive`.
- **Known today by another ID:** the ID that more readings carry stays, the other becomes a former ID (`status` `merged`). Our own readings since get the ID that stays; the platform's stored ones keep what they had. Today's ID always stays when a person decided it, it is in our file, the portal or a client follows it, or a person of the team page is it.
- **Left out:** private people, and names refused since. November's own refusals aren't known any more: such a name goes through the curation again.
  - The report gives the refused ones by kind, and says for how many only a word of the texts was refused, not the list's own name. The curation refuses bare titles as too general ("رئيس الوزراء"), and that word alone keeps the office out.
  - The list's own name counts however seldom November named it. Until the version of 26 December, late evening, it counted only from 3 times and 9 of 10 meant, so some refused names came back at 20:05 that day. The report has a line for them (`came back although the name was refused since`), and `--apply` takes them off the list again: the entity stays in the table as `rejected`, our readings that carry its ID lose it, and a name that was decided by it waits for the curation again. One that a person decided, or the portal or a client follows, stays.
  - A refused person's name on the list of then goes on today's list of refused names too. Otherwise the readings taken over, which use that name, would bring the person up again as somebody new.
  - The others go through the curation once more, under that name, when readings taken over name them.
- **The list of the refused ones, for our team.** The curation refuses a name without storing why, and it can be wrong. This shows each one's names, its kind, how often November's readings and ours name it, and who refused it when: people first, then the rest, the most often named first.

  ```bash
  kubectl exec -it deploy/<release>-analysis -- sb-analysis past-readings refused --show-names
  ```

  It prints names of people, so only to a terminal (`-it`): never in a Job, and please don't copy it into a chat or a file. Under each stands the command that brings it back:

  ```bash
  kubectl exec deploy/<release>-analysis -- sb-analysis past-readings refused --accept <entity ID>
  ```

  - Several IDs go in one command, separated by commas. It prints counts only, and changes nothing when one of the IDs isn't a refused one's.
  - The entity comes back with its ID of then, and what our own readings named by a sure name of it is linked. It is a person's decision from then on: the curation and this step leave it alone.
  - A word of the texts that was refused as too general stays refused.
- **The words of the texts.** A reading keeps only the list's own name of what it linked ("Korek Telecom"), never the word that stood there. So the words are learned from the texts read twice, without the AI: where November's reading has one entity and the reading since has one name in its place, that name is its spelling.
  - From 3 texts or more, and at least 9 of 10 times that entity: a sure name, which links by itself again.
  - From 2 texts or more, and at least 1 of 5 times: only a hint to the AI, which decides from the text. From one text only: left out.
  - An everyday word (`زين` is a company and also "good") is a hint at most: it is the name in fewer than half of the texts it stands in. Under 1 in 20 it is left out.
  - One that another entity has today isn't added.
- **What has no spelling yet** comes back with its English name. The curation adds the words as the texts bring them. **Keep `analysis.entities.auto: false` between this step and the version of 26 December, evening, that never makes two entities of one name;** an older one could give the same ministry a second ID.
- **Our own readings since** that name one of them without an ID get it, and the names' open candidates are closed.
- **The report also compares** the two readings of the texts read twice: how many of November's IDs are named by the same ID since, by another one, by a word without an ID, or not at all. `Left apart`: an entity of today that stands where one of November's did under quite another name. That isn't enough to merge them.
- **Again:** a second run finds them known, and adds what more texts read twice have taught since.
- **Measured here** (1.5 million readings, 8,000 entities, 67,000 texts read twice): reading takes 5 s, learning and planning 2 s, bringing 8,000 entities back 40 s (278,000 names linked), with 156 MB of memory. It works in steps of 50 entities, so a stopped run can simply be started again.

**4. The topics that were decided then** (since 26 Dec). Our topic list began again too. A reading keeps the topics it was given, known today or not, so this can come before or after step 5. The decisions are in ClickHouse, so it is a Job again, with a new value of `archiveReport.run`:

```yaml
archiveReport.enabled: "true"
archiveReport.run: "3"
archiveReport.report: past-topics
archiveReport.args: ["--from", "2026-11-01", "--until", "2026-12-20"]
```

It changes nothing and prints counts only, never a topic: what was approved, merged or rejected then and what would become of it; what the texts read twice carry today where an approved topic stood; how fast the list grows; and **what the longer list costs.**

- **A broad topic of another area:** split by all that stood in the text then, approved or not. `stood there then too`: only the finer topic is missing. `neither`: the two readings differ. The line `to compare` gives the same for texts without an approved topic, which is how much two readings of one text differ anyway.
- **New topics of this database:** how many proposals, and how many topics approved since, reach 5 to 200 texts. For a proposal those are the texts that proposed it; for an approved one most came after it joined the list, so the table doesn't say how often it was proposed before. A topic stays on the list for good, so this helps to choose `analysis.topics.approve_min_items`.
- **What the list costs:** the whole list goes along with every request, so each topic more makes every request dearer. The table shows it for several limits of `--min-readings`, with the share of the readings that the topics back on the list carry. It uses the requests of the last 24 hours and gives the cost as a share of `--daily-usd` (18). A `?` means that no request was made in that time.

Copy the analysis database, then run it with `"--apply"` added to `args` (and `"--min-readings", "20"`, the default, to choose the limit). All in one transaction, about 15 seconds as measured here (787 decisions, 600,000 of our own readings, 1.5 million past ones); proposals of new topics wait that long.

- **Approved then, unknown or only proposed since:** it comes back under its ID.
  - Carried by at least `--min-readings` readings, then and since: on the list at once.
  - By fewer: it waits as a candidate, off the list, and costs nothing. Once `analysis.topics.approve_min_items` new items propose it, the next curation puts it back without asking the model. Until then ClickHouse and the portal still have it as active, with its name, because nothing is published about it.
- **Approved both times, under two IDs:** the old ID stays (the portal's wish) and today's is merged into it, also when today's was only proposed. Today's stays instead when it is in our topic file, when a person decided on it (`topics approve` and the like), or when it has sub-topics: then the old one is merged into today's. The same topic means the same name in English or Arabic, or a name the list knows for it. One that means the same in other words is only counted.
- **Merged or rejected then:** that decision comes back too, so nobody pays for it again.
- **Decided since:** that stays.
- **Only proposed then:** left alone.
- **How to recognise them:** `analysis.topics.source` is `archive`. Each change is published on `analysis.topic.v1` like any other, with `merged_into`, and stored readings follow as after every curation.
- **Again:** a second run changes nothing.
- **To undo:** the copy from before. A single topic: `sb-analysis topics merge` or `reject`.

**5. `analysis.past_readings.apply: true`** takes them: right after an item comes in, and on each sweep for those that waited already. `sb_analysis_past_readings_total{kind,outcome}` counts them (`taken`; `stale`: changed or read meanwhile).

- **What the reading is then:** November's, on today's lists. An entity that was merged or is known by its name gets today's ID, a merged topic the one it went into. No second opinion follows (escalation, audit).
- **How to recognise one:** `analysis.analyses.taken_from` is `archive` and `taken_at` says when it was taken; `analyzed_at` is when the AI read it. Both are empty for every other reading.
- **To stop:** `apply: false`. What was taken stays.
- **To undo:** `sb-analysis reanalyze --taken --dry-run` says what reading them again would cost, and without `--dry-run` queues them (`--max-usd` caps it). The new reading replaces the old one as the current one; both are kept.
- **How many so far:** `sb-analysis past-readings report`.
- **Measured here:** a sweep over 300,000 waiting items takes 11 seconds and its pauses, a reading taken about 2 ms.

## Topics: the growing list

The model proposes topics missing from the list. They are deduplicated at once (same words in English or Arabic, or a brand or person name, which becomes an `@entity` topic) and kept as candidates on the items. Once a day, candidates used by `analysis.topics.approve_min_items` items (read by this database itself; November's readings don't count) go to the curation model: synonyms are merged, names rejected, the rest approved, and a new taxonomy version is recorded.
- **Find a topic from words** (English or Arabic): `sb-analysis topics find "electrical cuts"`. It prints the topics, their sub-topics, the number of items and the SQL condition.
- **Look:** `sb-analysis topics list` (candidates, most used first); `--status active|merged|rejected|all`.
- **Decide yourself:**
  - `sb-analysis topics approve --id services.water_shortage [--en "Water shortages" --ar "شح المياه" --parent services]`;
  - `sb-analysis topics merge --from services.power_cuts --into services.electricity`;
  - `sb-analysis topics reject --id other.some_gossip`;
  - `sb-analysis topics rename --id … --en … --ar …`.
  Merges and rejections re-point stored analyses and rebuild their rollups. A person's decision isn't undone when November's topics come back ([Past readings](#past-readings), step 4).
- **Approved before 23 December, and waiting since** (source `archive`): put back by the curation without the model, once `approve_min_items` new items propose them.
- **How many wait for the curation:** `sb_analysis_candidates_waiting{list}`, `topics` and `entities` (names), seen often enough to be decided. It is counted every 10 minutes and names nothing. When it stays near 0, `curate_every` can be longer again.
- **Run the curation now:** `sb-analysis topics curate`.
- **Import a new taxonomy file** (topics added or renamed; nothing is deleted): `sb-analysis topics import --file taxonomy.v2.yaml`.
- **Turn the growth off:** `analysis.topics.dynamic: false` (the file becomes a fixed list again).

- **How long the list is:** `sb_analysis_topics{state}`: `listed`, `resting` (off it until new texts propose them, November's waiting ones among them) and `little_used` (below).

### Topics that rest

Every topic on the list makes every request dearer, used or not (about 1.4 cents a day each at $18 a day). **`analysis.topics.rest`** (off) takes those that few texts carry off the list until new texts need them:

```yaml
analysis.topics.rest.apply: false     # only count them
analysis.topics.rest.after: 504h      # 3 weeks
analysis.topics.rest.min_share: 0.0001 # 1 in 10,000
```

- **Which:** once a day, those that stand in fewer than `min_share` of all texts, pictures and videos read within `after`. It is a share, so it stays right when more or less is read, and none rests for a time in which nothing was read. November's readings don't count.
- **Never:** a topic of the taxonomy file, one that a person decided on, one that joined the list within `after`, or one with a sub-topic on the list. To keep one for good: `sb-analysis topics approve --id …`.
- **What changes:** only the list that the AI gets. The name, the ID and the stored readings stay, and nothing is published: for ClickHouse and the portal the topic is as active as before. New texts about it get the broad topic above it.
- **It comes back** by itself, without asking the model, once `approve_min_items` new texts propose it. Those texts carry its ID already. A sub-topic brings the one above it along.
- **Look first:** `sb-analysis topics rest [--days 21]`, or the Job (`archiveReport.report: topics-rest`, `args: []`). It shows for several limits how many topics would rest and how often they were used; counts only, it changes nothing.
- **To undo:** `sb-analysis topics approve --id …` for one (it then never rests again). `apply: false` stops it; what rests comes back as described.

### A shorter request

The whole topic list goes along with every text request, so each topic costs money every day. Each topic's ID stands in a request up to three times: in the list, in the answer's schema as a topic allowed, and there again as a parent allowed for a proposal. `analysis.topics.schema_ids` says how much of the schema's part stays:
- **`all`** (default): both copies, as always.
- **`topics`**: without the parents. Saves about a sixth of what the list costs.
- **`none`**: without both. Saves about a third.

The model reads the list in every case, and our code checks every answer: a topic that isn't on the list is dropped, and a proposal with an unknown parent goes to the parent's own area or to `other`. `sb_analysis_output_repairs_total` counts both, as `invalid_topic` and `invalid_parent`.

**A long list can make the request fail.** On 27 December the list grew from 158 to 478 topics, and with `all` every text batch failed from then on ("Schema is too complex for compilation"). With `topics` the same texts went through, as did picture requests, whose schema lists the topics once too. The provider gives no number for how long a list may be.

**Compare before switching.** A Job reads a few hundred recent texts four times: twice as today, then each shorter way.

```yaml
archiveReport.enabled: "true"
archiveReport.run: "5"
archiveReport.report: topic-ids
archiveReport.args: ["--comments", "400", "--posts", "100", "--max-usd", "1"]
```

- **Cost:** it prints the expected cost first, and doesn't start above `--max-usd` or when the day's budget doesn't have it. The calls count in the day's spend as `topics_compare`.
- **It changes nothing:** no reading is stored or published. It prints counts only, never a text, a topic or a name.
- **The first table:** what each way gave (topics, proposals), what our code had to drop, and what it cost. `fixed part` is the measured size of what goes along with every request: the smaller it is, the more a way saves.
- **The other tables:** how often the readings differ, by topics, mood, names and so on. `the two` is how often two readings the same way differ (the noise), `this way` how often the shorter way differs from those two. **`ABOVE THE NOISE`** means that the difference is larger than chance explains.
- **`topics` counts any difference:** one topic more or less is one. `no topic in common` is the stricter count: the two readings share none. The areas have the same two lines.
- **One line above the noise out of 44 can be chance** (about one in 40 is, for equal ways). Run it again with `"--seed", "2"`, which draws other texts: a real difference shows again.
- **Another question, the same Job: how much did the wrong page name change?** Until 29 December a request of long posts named only its first post's page. With `--pages`, long posts are read three times: twice each under its own page, once all under the first one's.

  ```yaml
  archiveReport.enabled: "true"
  archiveReport.run: "6"
  archiveReport.report: topic-ids
  archiveReport.args: ["--pages", "--posts", "500", "--days", "3", "--max-usd", "0.8"]
  ```

  - It counts only the posts that aren't of their request's first page, in the same tables. For `first page for all`, `ABOVE THE NOISE` means that the wrong page name changed the readings.
  - `name a brand found in the first page's name` is the most direct figure: how often a post was read as naming a brand that only stands in the other page's name. Compare reading 3 with readings 1 and 2.
- **Then set** `analysis.topics.schema_ids`. The first requests after the change write the prompt's cache once more (a few cents). To go back: `all`.

### Requests that cost less

Three more settings make the text requests cheaper for the same texts, the same topics and the same fields. All are **off**, and each works alone:

| Setting | What changes | Why it saves |
|---|---|---|
| `analysis.grouping.pack_items: 20` | Comments of several posts share a request of up to 20, each group under its own post and page. Only comments of one platform and the same place in line; a comment asked again after a failure stays alone. | Every request pays for the instructions once more, and most posts have fewer than five comments waiting. |
| `analysis.topics.short_names: true` | The topic list without the names that say nothing more than the ID. The English name goes where the ID spells it out; the Arabic one stays where it has more words or the topic is something local (a ministry, the ration card, an occasion). | The names are most of the list, and the list is most of a request. |
| `analysis.answers.skip_empty: true` | An answer leaves out what it has nothing to say about: no proposal, no emotion, no toxicity, no flag, no private person. Our code reads a missing field as the empty one. | What the AI writes costs five times what it reads. |

- **In the readings:** the stored version says how a text was asked: `p5+names+skip+threads`. Past readings taken over from before stay valid.
- **`skip_empty` works with Claude and with a vLLM server of our own** (`server: vllm`). The service doesn't start with it and any other `openai_compat` provider on a text route: there, answers must have every field.
- **Compare first.** The Job reads the same texts as today twice, then each way alone, then all three together:

  ```yaml
  archiveReport.enabled: "true"
  archiveReport.run: "7"
  archiveReport.report: topic-ids
  archiveReport.args: ["--cheaper", "--comments", "400", "--posts", "100", "--per-post", "4", "--max-usd", "0.7"]
  ```

  - **Cost:** about $0.50. It prints the expected cost first and doesn't start above `--max-usd`. Nothing is stored or published, and it prints counts only.
  - **`--per-post 4`** keeps the groups small, as they are in production: with many comments of one post there is nothing to join. `--pack` is the most in one request (20).
  - **The verdict:** `PASSES` when the mood, the topics (`topics` and `no topic in common`), the names on our list and the flags differ no more than two readings of today do, and at most 1 text in 100 more stays without an answer. Otherwise `DOESN'T PASS`, with the fields. A way that fails is left out; the others can still go on.
  - **`found`** counts what each reading gave. A way that stops giving something rare, such as advertising, agrees with today on every text that has none, so look here too.
  - **`1,000 texts`** is what they would cost in batches, without what the cache costs at the start.
- **After turning one on:** the first requests write the prompt's cache again (a few cents). Watch `sb_analysis_refusals_total` and `sb_analysis_items_failed_total`: one refused comment sends a whole request back, and its comments are then asked one by one.
- **To go back:** `0`, `false`, `false`. Readings already made stay.

## Bots: flagged authors

Once a day every author with 5+ items in 30 days is scored from behaviour (bursts, volume, the same text in many threads, the same text as many other authors on the same day, replies within a minute, round-the-clock activity, spam share). Smaller accounts (2+ items) are scored when they took part in coordination, so networks of accounts that each post a little are caught. Score ≥45 is `suspected`, ≥70 `likely`.
- **Small accounts** (fewer than `min_items` items) are scored on their coordinated texts, not their share: three or more different texts, each posted by `coordination_authors` or more authors on the same day, are `suspected` on their own. One text pasted twice (a shared complaint, a boycott) is only noted (`network`, 15 points), because real customers do that too (22 Dec).
- **Look:** `sb-analysis authors list` (flagged, highest score first, with reasons). The author column shows:
  - for items read from the contract, the author's account ID (`tt:account:123`);
  - for items read from fbs's `fb.*` topics, fbs's pseudonymous author key, in hex.
  - Authors the platform hides are never scored.
- **Decide:** `sb-analysis authors mark --key <author> --as human --by "<your name>" --note "<why>"` ("not a bot"); `--as bot` (shows as `confirmed`); `--as none` (back to the score).
  - `<author>` is what the list shows: an account ID or a hex key. With an account ID, the platform comes from the ID.
  - Every item of the author follows, earlier ones too.
  - Only authors with an account ID are published on `analysis.author.v1`, keyed by that ID.
- **The log of decisions:** `sb-analysis authors log [--key <author>]`: who, when, why, the level before and after.
- On the pilot, run these through `make analysis-cmd ARGS='...'` (example: `make analysis-cmd ARGS="authors list"`).
- **Score now:** `sb-analysis authors score`.
- **Tune:** `analysis.bots` (thresholds, window, minimum items). Before showing bot flags to clients, review a sample of flagged authors: false positives (super-fans, giveaway hunters) are expected.

## fbs's cut-over to the contract

fbs moves from its own `fb.*` topics to the contract's `content.*` (REQ-018, from 13 Nov). It also backfills every stored Facebook post, comment and reply, with the same IDs (`fb:post:<post_id>`, `fb:comment:<comment_id>`).

- **How an item is matched:** by content ID, then by a hash of its kind, its text (whitespace collapsed) and its sorted media IDs. Same ID and same hash: unchanged, so nothing is queued and nothing is paid.
- **The same text with other files is no edit** (since 2 Jan 2027, every platform; `sb_analysis_items_ingested_total{outcome="new_files"}`). Until then a post or comment whose record named other pictures or videos than before was read and paid for again, though the text is what is read. fbs's posts with a single photo, video or reel came without their file's ID until its `8809921`, so each of them would have been paid twice when Facebook showed it again.
  - Its version, captions and tags are taken over. The stored list of files and the hash stay as they were, because requests under way and ClickHouse's readings are compared with them.
  - The files themselves are read as ever, each on its own. With `analysis.media_context` on, a post that still waits for its files waits for as many as it names now.
- **Adopted** (since 11 Nov, agreed by the master): the first contract version of an item already analysed from `fb.*` is not analysed again, whatever its hash. The two paths word posts (link titles) and name media slightly differently.
  - The item takes the contract's fields and envelope.version.
  - Its stored analysis is published on `analysis.result.v1` in the contract's format, with no AI call. Results of `fb.*` items stayed in Postgres until then (decision 17).
  - It counts as `sb_analysis_items_ingested_total{outcome="adopted"}`.
  - Why the item took its lane (`routing`), the tracked entities matched (`matched_entity_ids`) and how each name was found aren't stored with the old analysis. They are worked out anew from the text ([How a match was found](#how-a-match-was-found)).
  - The adopted item keeps its `fb.*` source and author keys in Postgres. The published record carries the contract's account and author IDs.
- **Not adopted:**
  - later versions (edits), which are analysed as usual;
  - items `fb.*` never got analysed (queued, skipped or failed), which are analysed and paid once. One still waiting whose contract copy is unchanged takes the contract's version (since 11 Nov), so its one analysis is published on `analysis.result.v1`;
  - an item marked analysed with no stored analysis, which is analysed as an edit.
- **Read one path, not both** (since 11 Nov): once fbs publishes its posts and comments on `content.*` (`contract.enabled`), set `analysis.inputs` from `[content, fb]` to `[content, fb-media]` in the same change.
  - **Done in production** on 11 Nov at 21:45 Iraq time (the master, #110, with fbs `3af55b0`); `values-production.yaml` reads `[content, fb-media]` since. `TestProductionConfig` fails if it drifts back.
  - **To check it:** the `sb-analysis starting` log line lists the inputs; in the consumer group `sb-analysis`, `fb.post.v1` and `fb.comment.v1` have no consumer (their lag only grows), while `fb.media.ready.v1`, `fb.erasure.v1` and `content.*` keep theirs.
  - `fb-media` reads only fbs's `fb.media.ready.v1` (acknowledged on `fb.media.processed.v1`) and `fb.erasure.v1`, not `fb.post.v1` or `fb.comment.v1`.
  - **Why:** an item read on both paths with a different hash (link titles, media names) is an edit each time either path re-scrapes it, and so is analysed again and again.
  - What's left unread on `fb.post.v1` and `fb.comment.v1` arrives through fbs's backfill on `content.*` with the same IDs. The comment sample is by ID, so the same 10% is kept.
  - If fbs also announces media on `content.media.ready.v1`, one path must go: then `fb-media` would read each file twice.
- **Media:** a re-announced file whose SHA-256 was analysed before is reused at no cost, so fbs should send `sha256` on `content.media.ready.v1`.
  - **Two copies at the same moment** (since 2 Jan 2027): Instagram sends a carousel's own picture and the first one in it together, and they are one file. The second waits a minute at a time while the first is read (`waiting_for_twin`), then takes over its result. Before, two workers could take both, and both were paid. Both keep a result of their own on `analysis.media.v1`.
- **Older readings are ignored** (since 11 Nov, agreed with fbs): fbs's `envelope.version` is the reading's time (`observed_at` in microseconds) and only rises per item. A contract copy at or below the stored version is the same reading again or an older one: nothing is written, queued, paid or counted in the sample (`sb_analysis_items_ingested_total{outcome="stale"}`).
  - **Why:** a pilot copy (read 1–7 Nov) of a comment production also read (from 10 Nov) would otherwise be an edit: paid for again, its older text replacing the newer. A redelivered older reading arriving after a newer one is the same case.
  - **Not compared:** items stored from fbs's own topics have no version (0), so their first contract copy is adopted or unchanged as before. **Run the production backfill before the pilot's:** it gives those items their production version first, so the pilot's older copies of them are then ignored. The other way round, an analysed one would be adopted with the pilot's older text.
  - Deletions and erasures apply whatever their version.
  - **A newer version with the same text** (fbs adding a video's captions, D-056) is unchanged: captions aren't part of the input hash, so nothing is analysed or paid. The captions are stored, and so is the newer version (since 12 Nov), so an older reading after it is stale.
  - **Captions feed the video's transcript only if they're stored before its analysis.** A video analysed before its captions arrive keeps its Whisper transcript (the own server, free) and isn't analysed again.
- **The backfill:** adopted and unchanged items aren't queued, so the ingest pause doesn't hold them. Each costs a few database writes: a pace of up to about 200 items a second is fine.
  - **Comments under the sample:** a comment already stored (every `fb.*` comment from before D-053) is kept, and adopted if analysed. One never seen is kept only if it is in the 10% sample. Backfilled comments count in `comment_sample_daily` on the day they arrive, so that day's received and sampled counts include them.
  - **Live first** (since 11 Nov, the master): a post or comment whose `provenance.mode` is `CRAWL_MODE_BACKFILL` is [history](#history) (since 23 Dec at a priority of its own, 3; before, background, 2), even from a hot account or naming a tracked entity. A claim takes everything else waiting before it, however long it has waited.
    - A live copy of the same item lowers its priority to the live one's (the queue keeps the lower of the two).
    - A round's thread and page top-up still takes the backfill items of the threads and pages it claimed, so they ride along in live requests. That costs less than sending them alone later, but it is spend from the same daily caps.
    - With a large live queue, backfill items wait until it is drained, within the day's caps.

## Re-analysis

Always estimate first:
```bash
sb-analysis reanalyze --model claude-haiku-5-5 --since 2026-10-01 --dry-run
```
Then queue with a cap:
```bash
sb-analysis reanalyze --model claude-haiku-5-5 --since 2026-10-01 --max-usd 50
```
Filters: `--platform`, `--source`, `--entity`, `--taxonomy-not tax-v1`, `--taken` ([past readings](#past-readings)), `--sample 0.1`, `--limit`. Re-analysis runs on the batch lane at background priority and stops at the budget.

## Changing a model, prompt or taxonomy

1. Run the evaluation with the new configuration (`sb-eval run` + `sb-eval report`). It must match or beat the current one within the confidence interval.
2. Run both on an overlap sample. Then compare the label distribution of `purpose = 'current'` analyses before and after the switch over the same items:
   ```bash
   sb-analysis reanalyze --sample 0.01 --since <30 days ago> --route <route> --max-usd <cap>
   ```
   with the new model configured on that route.
3. Change `analysis.routes.<route>`. At start the service records the change in `analysis.model_changes`, the series break that dashboards and the agent must show.
4. If trends must stay continuous for a client, re-analyse their tracked entities' history (see [Re-analysis](#re-analysis)).

## Building if fbs's repository goes private

The build imports `github.com/abdullah95k/securebrand-microservices` (fbs's protos and migrations). Today it comes from the public Go proxy. If that repository is made private, new versions of it can only be fetched straight from GitHub with a token. The build is ready for that and works both ways:

- **The token:** a fine-grained GitHub token with read-only Contents access to that one repository. It is saved as the repository secret `GO_MODULES_TOKEN` (GitHub: Settings, Secrets and variables, Actions); never in chat, a file or a log.
- **CI and releases:** each job sets `GOPRIVATE` and a Git rewrite with the token when the secret is set (`.github/scripts/private-go-modules.sh`), and passes it to the image builds. Without it, nothing changes. The job log says which path it took.
- **Images built elsewhere** (the platform builds production's images from a commit): pass the token as a build secret, for `sb-analysis` and `analysis-media`:
  ```bash
  docker build --secret id=go_modules_token,env=GO_MODULES_TOKEN -f deploy/docker/Dockerfile --target sb-analysis .
  ```
  The token reaches only the module download step (`deploy/docker/Dockerfile`) and is never written to a layer. The face server's image needs no Go modules.
- **On a developer's machine:** `export GOPRIVATE=github.com/abdullah95k/securebrand-microservices`, with Git able to read the repository (for example `gh auth setup-git`).
- **Order:** add the secret first and let CI pass with it while the repository is still public. A direct fetch gives the same checksum as `go.sum` (checked on 22 Dec), so nothing else changes. Then change the visibility.

## Agent access (read-only roles)

```bash
sb-analysis agent-role --client acme --name "Acme" --role sb_agent_acme --password-file /run/secrets/sb_agent_acme
```
`--client` is the portal's organisation ID (see [Entities](#entities-brand-list-and-review)). This creates a login role that:
- can read only the `agent` views, scoped to the client's tracked entities (`client_entities`) and monitored sources (`sb-analysis sources monitor --client acme --source fb:page:123`);
- runs read-only, with a 15 s statement timeout, a 1 GB temp-file limit and 5 connections.

The password file is created by the operator. Never pass passwords on the command line or in chat.

Never make one for a portal organisation unless the owner decides (the master, 21 Dec): it would see every item and text from the organisation's sources, outside the portal's rules. The client sources consumer never makes one ([Client sources](#client-sources)).

## Metrics

| Metric | Meaning |
|---|---|
| `sb_analysis_items_ingested_total{outcome}` | new, edited, unchanged, new_files (the same text with other pictures or videos in its record: not read again), skipped, deleted, redacted, suppressed; refiled (a post that took its real ID) and moved (a comment that changed post) |
| `sb_analysis_comment_reads_total{platform,reason}` | new comments queued to be read, by reason: brand, hot, top, sample ([Reading the loud comments](#reading-the-loud-comments)) |
| `sb_analysis_named_entities_total{platform,type}` | names found without the AI in the texts of published results ([How a match was found](#how-a-match-was-found)) |
| `sb_analysis_comments_light_total{platform,selection}` | new comments of pages that are followed lightly, by what was taken (top, newest) ([Reading the loud comments](#reading-the-loud-comments)) |
| `sb_analysis_comments_left_out_total{platform}`, `sb_analysis_comments_holding` | comments of the sample held unread because the queue was full, and 1 while that happens ([Queue backlog](#queue-backlog)) |
| `sb_analysis_ingest_delay_seconds{part}`, `sb_analysis_ingest_store_seconds_total{part}`, `sb_analysis_ingest_records_total{part}`, `sb_analysis_ingest_retries_total{part}` | each reader of the input topics: the age of its oldest record, its time spent storing, its records, the shares it had to store again ([Comments that arrive faster than they are stored](#comments-that-arrive-faster-than-they-are-stored)) |
| `sb_analysis_posts_waiting`, `sb_analysis_comment_tops_waiting_total{platform}` | posts waiting for analysis (with `max_waiting_posts`); old comments among their post's top ones that stay held for want of room, each time the post is ranked (with `hold_old_top`; [Queue backlog](#queue-backlog)) |
| `sb_analysis_comments_read_back_total{outcome}` | older comments the sample takes in since its share went up, looked for in ClickHouse: `known` (read before), `missing`, `read` ([Reading older comments](#reading-older-comments-after-the-share-went-up)) |
| `sb_analysis_old_comments_checked_total{outcome}`, `sb_analysis_old_comments_set_aside_total` | old comments waiting for a reading that were looked at: `there`, `missing`, `other`, `page`, `named`, `busy`; and those put back among the ones held unread ([Old comments off the waiting list](#old-comments-off-the-waiting-list)) |
| `sb_analysis_comment_ranks_trimmed_total` | rows below their post's best, or of posts nobody counted for long, taken out of the ranking ([A shorter ranking](#a-shorter-ranking)) |
| `sb_analysis_comment_counts_total` | comment counts received without their text (partial comment records, `content.metrics.v1`) |
| `sb_analysis_items_analyzed_total{route,model,outcome}` | written, stale (edited meanwhile), duplicate |
| `sb_analysis_candidates_waiting{list}` | names (`entities`) and topics (`topics`) seen often enough that wait for the curation ([Topics](#topics-the-growing-list)) |
| `sb_analysis_past_readings_waiting{kind,reading}`, `sb_analysis_past_readings_total{kind,outcome}` | what waits, by the reading from before this database held for it, and those taken instead of asking the AI ([Past readings](#past-readings)) |
| `sb_analysis_items_failed_total{route,reason}` | missing, invalid, truncated, refused, error |
| `sb_analysis_items_deduplicated_total{route}` | items that shared the answer of an identical item of the same thread and parent (not sent to the model) |
| `sb_analysis_cost_usd_total{route="curation"}` | the daily topic curation calls |
| `sb_analysis_tokens_total`, `sb_analysis_cost_usd_total` | token usage and spend by model and route |
| `sb_analysis_keyword_discovery_days_total{outcome}`, `sb_analysis_keyword_discovery_items_total{kind}` | the keyword list that grows: days counted (or failed), items read and matched |
| `sb_analysis_keyword_candidates_total{source,outcome}`, `sb_analysis_discovered_keywords{state}` | discovered keyword candidates written, and discovered terms by state |
| `sb_analysis_compared_search_words{kind,count}` | search words in the last comparison with posts from abroad: discovered terms and variants, compared and found to be everyday words |
| `sb_analysis_keyword_checks_total{outcome}`, `sb_analysis_discovered_keyword_changes_total{change}` | the model check of discovered terms, and their lifecycle (activated, deactivated, expired, blocked) |
| `sb_analysis_keyword_actions_total{action,outcome}` | the portal's keyword actions: applied, unchanged, replayed, stale, refused (by why), invalid; each is answered on `analysis.keyword_action_outcomes.v1` once `outcomes` is on |
| `sb_analysis_face_actions_total{action,outcome}` | the portal's face actions: applied, replayed, refused, invalid_id, invalid |
| `sb_analysis_face_action_refusals_total{reason}` | the portal's face actions refused, by class as answered on `analysis.face_action_outcomes.v1` |
| `sb_analysis_location_records_total{outcome}`, `sb_analysis_location_decided_total{outcome}`, `sb_analysis_location_published_total{outcome}` | account locations ([Account location](#account-location-d-101)): records read, stored or undecodable; accounts decided known, unknown or changed; records, tombstones and unchanged |
| `sb_analysis_location_decide_pending`, `sb_analysis_location_publish_queue` | accounts waiting for the location decision and for its publish job |
| `sb_analysis_audience_comments_total{outcome}`, `sb_analysis_audience_rolled_total` | the comment network ([Comment network](#comment-network-d-101-l5a)): comment records counted, repeated or too old; rows rolled into monthly totals |
| `sb_analysis_audience_rows{table}`, `sb_analysis_audience_bytes` | the comment network's rows (estimates) and disk use |
| `sb_analysis_audience_mix_total{outcome}`, `sb_analysis_audience_mix_window_end_seconds` | the audience mix ([Audience mix](#audience-mix-d-101-l5b)): mixes written, unchanged, withdrawn or skipped; the last finished window's end |
| `sb_analysis_dialect_labels_total{value}`, `sb_analysis_dialect_filled_total`, `sb_analysis_dialect_label_seconds_total` | the local detector at ingest ([Labels at ingest](#labels-at-ingest-l2b)): comment records by label, old rows labelled when read again, time spent |
| `sb_analysis_dialect_model_id`, `sb_analysis_dialect_model_bytes` | the dialect model the ingest role loaded (0: none) and its memory |
| `sb_analysis_client_sources_records_total{outcome}`, `sb_analysis_client_sources_behind`, `sb_analysis_client_sources_syncs_total` | the portal's organisation sets ([Client sources](#client-sources)): records by outcome (stored, applied, closed, repeated, invalid, unanswered), records not yet stored, apply switch syncs at start |
| `sb_analysis_client_sources_pages`, `sb_analysis_client_sources_comment_days`, `sb_analysis_client_sources_comments_per_day`, `sb_analysis_client_sources_est_usd_per_day` | the portal's organisation sets' totals, refreshed daily ([Client sources](#client-sources)): pages listed (each once), the whole days of the last 30 the comment network covers, comments a day over them (NaN while 0), the estimated AI cost a day at real-time prices (posts only while 0); the same in every ingest pod (`max()`) |
| `sb_analysis_tracked_brands{state}`, `sb_analysis_tracked_brands_records_total{outcome}`, `sb_analysis_tracked_brands_behind` | the brands the portal follows by state ([Tracked brands](#tracked-brands)), their records by what became of them, and records not yet handled |
| `sb_analysis_tracked_names_records_total{outcome}`, `sb_analysis_tracked_names_behind`, `sb_analysis_tracked_names`, `sb_analysis_tracked_names_warning{kind}` | the names the portal's organisations follow ([Tracked names](#tracked-names)): records by outcome (stored, repeated, older, invalid), records not yet stored, names held, and 1 for a set that is `empty` or `halved` |
| `sb_analysis_tracked_names_comments_total{outcome}` | comments seen for the first time: `looked` through, `named` (hold a name), `extra` (nothing else has them read) |
| `sb_analysis_tracked_names_state{state}`, `sb_analysis_tracked_names_loud` | names by state ([Tracked names](#tracked-names)), and those that passed and are in more than 1% of a day's comments |
| `sb_analysis_tracked_names_reads_total{kind}`, `sb_analysis_tracked_names_limit_used`, `sb_analysis_tracked_names_waiting` | comments read only for a name (`new` as they came, `held` later), the part of the day's limit used, held comments that wait to be read |
| `sb_analysis_tracked_names_common`, `sb_analysis_tracked_names_extra_per_day`, `sb_analysis_tracked_names_est_usd_per_day` | refreshed daily: names in more than 1% of all comments, extra comments a day and what reading them would cost (NaN: not measured yet); the same in every ingest pod (`max()`) |
| `sb_analysis_queue_depth`, `sb_analysis_queue_oldest_seconds` | queue by lane and route |
| `sb_analysis_spent_today_usd`, `sb_analysis_budget_paused` | budget |
| `sb_analysis_provider_no_credit_timestamp_seconds{provider}` | when the provider last refused a request because the account has no credit ([No credit at the provider](#no-credit-at-the-provider)) |
| `sb_analysis_media_total`, `sb_analysis_media_ttl_at_risk`, `sb_analysis_media_ttl_at_risk_new`, `sb_analysis_media_ttl_at_risk_accounts` | media outcomes and deadlines (`_new`: what is meant to be read; `_accounts`: commenters' own pictures) |
| `sb_analysis_output_repairs_total` | values validation fixed (invalid topics, private persons dropped). `cut_name`: names beyond the 12 that a reading keeps; the names that clients follow stay first, then the others of our list. `cut_listed_name`: those of them that are on our list; should stay near 0 |
| `sb_analysis_fallback_total`, `sb_analysis_refusals_total` | fallback use and refusals |
| `sb_analysis_outbox_backlog`, `sb_analysis_published_total` | outbox |
