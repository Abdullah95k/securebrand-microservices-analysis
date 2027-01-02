# The AI database keeps only what is waiting

*Design, 27 December 2026. Nothing of it is switched on yet.*

**The owner's yes** (27 Dec, about 15:05 Iraq time, in this service's own session): comments, their readings and the old list of set-aside comments may be deleted here once ClickHouse is proven to have them, with a check before each deletion. A missing vector doesn't hold a deletion up. The size must not depend on how many comments are read. Not before about 7 January, and not before the daily copy has been read back.

**Asked by the owner** (27 Dec, through the platform session): a comment that doesn't go to the AI is deleted here once ClickHouse has it, and one that does is deleted after the AI is done. It must hold when more comments are read later, up to all of them.

## Size

Measured on 27 Dec, 13:00 to 14:23: the database grows by about 37 GB a day. Row sizes are measured; the volumes (about 16.5 million new comments a day, history included) come from those 83 minutes, so they are rough.

| Share read | As today, growth a day | As today, after 30 days | New, steady | New, at the day's fullest |
|---|---|---|---|---|
| 10 % | 44 GB | about 1,300 GB | about 80 GB | about 100 GB |
| 50 % | 52 GB | about 1,600 GB | about 84 GB | about 125 GB |
| 100 % | 62 GB | about 1,850 GB | about 88 GB | about 155 GB |

- **It stops growing with the comments, at any share.** These are calculations from the measured row sizes, not measurements. Posts, their pictures and videos and the accounts stay for good, so those still add to it.
- **The day's fullest** is just before the nightly keyword count, as nothing leaves before its day was counted. A comment held unread takes about 1 KB until then, one that was read about 3.1 KB: at 10 % up to about 13 GB and 6 GB, at 100 % nothing and up to about 57 GB. The memory of what was read is in it too (about 1 GB and 9 GB). If all comments are to be read one day and that is too much, the count can be fed from the short record, or run every few hours; neither is built.
- **More comments waiting than the money reads** can't grow it without end: `analysis.backpressure` holds the queue at 3 million, about 9 GB. Until 29 December the top comments of old posts were outside that limit (one platform's first load alone put 2.2 million in the queue in a day); with `hold_old_top` they stay set aside too.
- **Not in the new size:** `audience_comments`, the comment network (107 bytes for every comment, 35 days: up to 62 GB at any share), and the vectors made until now, which move to ClickHouse ([`text-vectors.md`](text-vectors.md)).

## What stays, and for how long

| Table | Now | New |
|---|---|---|
| `comment_holds` | every comment not read, for good | the short record for 6 to about 27 hours, in pieces of 3 hours that are dropped whole; then ClickHouse alone |
| `content_items`, `analyses`, `entity_mentions` | for good | comments: one by one, 6 to about 27 hours after they came, once every route is done and ClickHouse has text and result. Posts stay |
| `content_index` | for good | comments: goes with the reading. What must be remembered (text hash, post, hour and what the bot scores need) becomes 16 bytes more in the comment network's row, for 35 days, so nothing is paid twice and the bot scores keep working. A comment without such a row, or whose row goes soon, is remembered for two weeks in `comments_left` |
| `comment_ranks` | every comment, about 330 bytes each with the indexes | each post's best 100 with a like or a reply, for as long as the post's comments are still counted, and 35 days more |
| `past_readings` | November's readings | goes about mid-January, with the owner's yes |

- **Why 6 hours and not at once:** most top comments are read within minutes of their first sighting. Counted on 27 Dec (about 1 page in 500): of the comments set aside and read later, none on TikTok, Facebook and Instagram was read more than an hour after its text came, and 20 of 997 on YouTube more than 6 hours. The rows were 1 to 4 days old, so the count is repeated on 29 December. With the text still here, live reading never waits for ClickHouse, and an outage there stops nothing.
- **Never before the nightly keyword count** (03:00) has read a day's comments. So a comment set aside in the morning waits until the next night. What that costs is in the last column of the table above. In return the count doesn't read ClickHouse twice a night, and it can't miss a comment.
- **How the pieces work** (`analysis.comments.pieces`): `comment_holds` stays one table for everybody who reads it. Underneath, each 3 hours are a table of their own, and the list from before is the first of them. A comment that comes again with something new moves to the newest piece, so an old piece only gets emptier. Dropping a piece gives its disk back at once; deleting rows wouldn't. Built and off: the [runbook](../runbooks/analysis.md#held-comments-leave-for-clickhouse) says what each switch does.
- **The best 100** (`analysis.comments.ranks`): a post's best 100 are 26 % of the ranking's rows; the top 50 are read. A comment without a like or a reply, about 70 %, gets no row at all, because it can't be read as a top one. The one of 27 December doesn't name these counts; the owner said yes to them on 1 January 2027.
  - **Why the days too:** each post's best 100 alone would still grow with every new post, by about 1.4 GB a day (calculated). So a post none of whose comments was counted for 35 days leaves the ranking. If it is seen again, its comments are ranked anew.
  - **Nothing is lost with a row:** it holds a comment's likes and replies, and ClickHouse keeps every observation of them. The comment itself isn't touched.
  - **A comment that was read, has left and climbs later** isn't fetched and paid for again: what is remembered of it says so, also when it had no row in the ranking.
  - Built and off ([runbook](../runbooks/analysis.md#a-shorter-ranking)). In a test with a million rows 27,000 went in a second, and storing a comment's counts took about 0.1 ms longer.
- **The daily totals** are sums, rebuilt from the readings here. So a removed reading's share is added to a table of carried totals (`rollup_…_daily_left`) in the same transaction, and a rebuilt day is the carried totals plus what is still here. Merging two topics or names, or erasing an account, changes the carried totals too.
- **How the read ones leave** (`analysis.comments.read_leaves`): in passes over all comments that were read, 5,000 in one transaction. A pass begins when the keyword discovery has counted another day, or 12 hours after the last. It goes on where it stopped, also after a restart. A comment that is edited, read again or deleted between the lookup and the deletion stays for the next pass. Built and off ([runbook](../runbooks/analysis.md#read-comments-leave-for-clickhouse)). In a test 3,800 left in a second; reading every comment needs about 190.
- **One that climbs later** is fetched by its ID. Not found yet: it is tried again after 10 minutes, 1, 6, 24 and 72 hours.
- **When the share goes up** (`analysis.comments.read_back`): new comments are read at the higher share at once. Older ones that it takes in are looked for in ClickHouse, month by month and in the table's own order, so each part of the table is read once. The rule is the sample's own, computed there (tested to give the same comments). Those never read come back and are read within the day's money. Built and off ([runbook](../runbooks/analysis.md#reading-older-comments-after-the-share-went-up)).
- **When a page joins the set read in full** (`analysis.comments.full.fetch`): its older comments that have left are looked for in ClickHouse in the same way, once for each page, and read for the set's own money. Built and off ([runbook](../runbooks/analysis.md#every-comment-of-a-chosen-set)).
- **Other readers of `comment_holds`:** a new tracked name reads ClickHouse (names are matched here and never sent in a query); keyword discovery reads the pieces. The commenter counts come from `audience_comments`, "left out" from the daily counts, and a picture's time is stored with its job.
- **A post that gets another ID** takes along its comments in `comment_ranks`. The others need nothing: they come under the new ID with their next counts.

## Old comments that wait

On 2 January 5,954,112 old comments waited for a reading, 76 % of the list. Reading them would cost about $397, more than the $600 a month for the AI leaves. They were never read and nobody is going to read them soon, but they are kept here in full, and they hold the list above its limit, which keeps `hold_old_top` and `read_back` from ever working.

They go back to the comments held unread, with the same record as if they had been held when they came (`analysis.comments.old_waiting`). From there they leave with their piece like all others, proven in ClickHouse once more.

- **Proven before they go:** each is looked up in ClickHouse with its text right before, though it only moves. So a comment ClickHouse lacks keeps its place on the list and isn't lost later with a piece.
- **What stays:** comments on pages clients have or watch, of the set read in full, and those that name a brand or a name of the portal's list. New comments (`history.after`) and all posts.
- **Top ones keep their claim:** their post goes on the list of posts to be ranked again, so they come back by themselves once there is room and the setting is off. The sample comes back through `read_back`.
- Counted only at first, in small steps, not between 03:15 and 06:30. Built and off ([runbook](../runbooks/analysis.md#old-comments-off-the-waiting-list)).

## Proof before each deletion

**Held unread:** the IDs of a piece are asked in ClickHouse and the texts compared here. One missing or different moves to the newest piece and is asked again with it; more than 5 % of them, or no answer: the piece stays, with an alert.

**Read:** each comment is proven by itself, right before it goes. ClickHouse must have this text or a later record of the comment, and this very reading: the same version of the same input. A reading taken over from November needs a reading of the same input there. One that isn't proven stays and is asked again in the next pass.

A missing vector isn't a reason to stay: it is made from the text in ClickHouse. Logs hold counts only.

A lookup reads at least 8,192 rows for each ID and part of the table, as that is sorted by ID. So IDs are asked in sorted batches: in a test table of 6.75 million rows, 100 scattered IDs read 3.5 million rows and 5,000 read about the whole table, in 0.8 seconds with 2 threads.

## Steps

1. The count `sb-analysis comments stored` ([runbook](../runbooks/analysis.md)): how long after their text comments set aside are still read, and how much of the ranking is ever used. It decides the 6 hours and the 100.
2. The lookup `sb-analysis comments archived` (the same runbook): whether ClickHouse has the comments set aside with the same text, and how soon. It changes nothing. The pieces use the same lookup as their proof.
3. `analysis.comments.short_holds` on (29 December). The new table uses the same short record.
4. Built and switched off (27 Dec): the table in pieces; their proof and dropping, with fetching by ID; removing what was read, with the carried totals; the shorter ranking; the old list's way out (6); reading older comments back when the share goes up. The search for a new tracked name in ClickHouse isn't built: with `pieces.drop` on, `tracked_names.apply` reads what comes in from then on (`held_days: 0`), and that is enough (2 January). Comments that wait for their turn to be read stay here when their piece goes.
5. After the pilot has started (about 7 January), one at a time, the first of them comparing only for a day.
6. Last, the old list, by then the first piece (`pieces.old_list`): its IDs are proven in ClickHouse by the same rule as a piece's, then it is dropped, which gives its disk back at once. It goes only after a piece has gone.

## What is lost

- **The second copy.** ClickHouse is copied weekly and Kafka keeps 7 days, which covers the gap only just. A daily copy of `comments` and `item_analysis` comes before the first deletion.
- Reading old comments again with another model or topic list first needs a fetch from ClickHouse.
- Merging two topics or names no longer changes old comments here, only their totals. ClickHouse never had those changes, so the portal sees no difference. A comment that had both topics counts twice in the merged one's totals.
- A name not linked to anything yet can't be linked later in a comment that has left.
- When a post gets another ID, the readings of its comments that have left keep the old one in ClickHouse. That concerns posts filed wrongly before 22 December: in November 2 of 122,432.
- An edited comment that comes back is read again, as today, and counts in the daily totals once more. So does one that comes again after its memory is gone (2 to 5 weeks).
- A comment of the sample that climbs into its post's top 50 after it left keeps `sample` as its reason, and a reply whose parent has left is read without the parent's text.
- What the bot scores call a bot is set when the comment leaves: a writer called a bot later doesn't change the carried totals.
- The model that checks new keywords sees fewer comments as examples, since those of the counted day begin to leave right after the count. Posts stay.
