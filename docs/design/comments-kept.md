# The AI database keeps only what is waiting

*Design, 27 December 2026. Nothing of it is switched on yet.*

**The owner's yes** (27 Dec, about 15:05 Iraq time, in this service's own session): comments, their readings and the old list of set-aside comments may be deleted here once ClickHouse is proven to have them, with a check before each deletion. A missing vector doesn't hold a deletion up. The size must not depend on how many comments are read. Not before about 7 January, and not before the daily copy has been read back.

**Asked by the owner** (27 Dec, through the platform session): a comment that doesn't go to the AI is deleted here once ClickHouse has it, and one that does is deleted after the AI is done. It must hold when more comments are read later, up to all of them.

## Size

Measured on 27 Dec, 13:00 to 14:23: the database grows by about 37 GB a day. Row sizes are measured; the volumes (about 16.5 million new comments a day, history included) come from those 83 minutes, so they are rough.

| Share read | As today, growth a day | As today, after 30 days | New, steady |
|---|---|---|---|
| 10 % | 44 GB | about 1,300 GB | about 80 GB |
| 50 % | 52 GB | about 1,600 GB | about 84 GB |
| 100 % | 62 GB | about 1,850 GB | about 88 GB |

- **The share hardly matters:** what is read leaves within hours, and the small memory has a row for every comment, read or not. (The first version of this design kept a reading for a day and a memory of the read ones only: 79 to 155 GB.) These are calculations from the measured row sizes, not measurements.
- **More comments waiting than the money reads** can't grow it without end: `analysis.backpressure` holds the queue at 3 million, about 9 GB.
- **Not in the new size:** `audience_comments`, the comment network (107 bytes for every comment, 35 days: up to 62 GB at any share), and the vectors made until now, which move to ClickHouse ([`text-vectors.md`](text-vectors.md)).

## What stays, and for how long

| Table | Now | New |
|---|---|---|
| `comment_holds` | every comment not read, for good | the short record for 6 to about 27 hours, in pieces of 3 hours that are dropped whole; then ClickHouse alone |
| `content_items`, `analyses`, `entity_mentions` | for good | comments: in hourly steps, once every route is done and ClickHouse has text and result. Posts stay |
| `content_index` | for good | comments: goes with the reading. What must be remembered (text hash, hour, whether it was read) becomes about 16 bytes more in the comment network's row, which every comment has for 35 days, so nothing is paid twice and the bot scores keep working. After that `item_analysis` in ClickHouse is asked before paying |
| `comment_ranks` | every comment | each post's best 100 |
| `past_readings` | November's readings | goes about mid-January, with the owner's yes |

- **Why 6 hours and not at once:** most top comments are read within minutes of their first sighting. Counted on 27 Dec (about 1 page in 500): of the comments set aside and read later, none on TikTok, Facebook and Instagram was read more than an hour after its text came, and 20 of 997 on YouTube more than 6 hours. The rows were 1 to 4 days old, so the count is repeated on 29 December. With the text still here, live reading never waits for ClickHouse, and an outage there stops nothing.
- **Never before the nightly keyword count** (03:00) has read a day's comments. So a comment set aside in the morning waits until the next night. That is up to about 15 GB more than 6 hours alone at the day's fullest, at any share read. In return the count doesn't read ClickHouse twice a night, and it can't miss a comment.
- **How the pieces work** (`analysis.comments.pieces`): `comment_holds` stays one table for everybody who reads it. Underneath, each 3 hours are a table of their own, and the list from before is the first of them. A comment that comes again with something new moves to the newest piece, so an old piece only gets emptier. Dropping a piece gives its disk back at once; deleting rows wouldn't. Built and off: the [runbook](../runbooks/analysis.md#held-comments-leave-for-clickhouse) says what each switch does.
- **The best 100:** a post's best 100 are 26 % of the ranking's rows; the top 50 are read.
- **The daily totals** are sums, rebuilt from the readings here. So a removed reading's share is added to a table of carried totals in the same transaction, and a rebuilt day is the carried totals plus what is still here.
- **One that climbs later** is fetched by its ID. Not found yet: it is tried again after 10 minutes, 1, 6, 24 and 72 hours.
- **Other readers of `comment_holds`:** a new tracked name reads ClickHouse (names are matched here and never sent in a query); keyword discovery reads the pieces. The commenter counts come from `audience_comments`, "left out" from the daily counts, and a picture's time is stored with its job.
- **A post that gets another ID** finds its comments in `comment_ranks` today. With only the best 100 there, the others come from ClickHouse.

## Proof before each deletion

The IDs of a piece are asked in ClickHouse and the texts compared here; for a comment that was read, its result must be there too. One missing or different moves to the newest piece and is asked again with it; more than 5 % of them, or no answer: the piece stays, with an alert. A missing vector isn't a reason to stay: it is made from the text in ClickHouse. Logs hold counts only.

A lookup reads at least 8,192 rows for each ID and part of the table, as that is sorted by ID. So IDs are asked in sorted batches: in a test table of 6.75 million rows, 100 scattered IDs read 3.5 million rows and 5,000 read about the whole table, in 0.8 seconds with 2 threads.

## Steps

1. The count `sb-analysis comments stored` ([runbook](../runbooks/analysis.md)): how long after their text comments set aside are still read, and how much of the ranking is ever used. It decides the 6 hours and the 100.
2. The lookup `sb-analysis comments archived` (the same runbook): whether ClickHouse has the comments set aside with the same text, and how soon. It changes nothing. The pieces use the same lookup as their proof.
3. `analysis.comments.short_holds` on (29 December). The new table uses the same short record.
4. Built and switched off: the table in pieces; their proof and dropping, with fetching by ID; removing what was read, with the carried totals; the shorter ranking; reading older comments back when the share goes up.
5. After the pilot has started (about 7 January), one at a time, the first of them comparing only for a day.
6. Last, the old list, by then the first piece: its IDs are proven in ClickHouse, then it is dropped, which gives its disk back at once.

## What is lost

- **The second copy.** ClickHouse is copied weekly and Kafka keeps 7 days, which covers the gap only just. A daily copy of `comments` and `item_analysis` comes before the first deletion.
- Reading old comments again with another model or topic list first needs a fetch from ClickHouse.
- Merging two topics or names no longer changes old comments here. ClickHouse never had those changes, so the portal sees no difference.
