# The AI database keeps only what is waiting

*Design, 27 December 2026. Nothing of it is switched on, and nothing is deleted before the owner's own yes.*

**Asked by the owner** (27 Dec, through the platform session): a comment that doesn't go to the AI is deleted here once ClickHouse has it, and one that does is deleted after the AI is done. It must hold when more comments are read later, up to all of them.

## Size

Measured on 27 Dec, 13:00 to 14:23: the database grows by about 37 GB a day. Row sizes are measured; the volumes (about 16.5 million new comments a day, history included) come from those 83 minutes, so they are rough.

| Share read | As today, growth a day | As today, after 30 days | New, steady |
|---|---|---|---|
| 10 % | 44 GB | about 1,300 GB | 79 GB |
| 50 % | 52 GB | about 1,600 GB | 113 GB |
| 100 % | 62 GB | about 1,850 GB | 155 GB |

Not in the new size: the embeddings (7 to 8 GB a day at today's budget; the owner decides about them), and `audience_comments` (107 bytes for every comment, 35 days: up to 62 GB at any share), which needs a step of its own.

## What stays, and for how long

| Table | Now | New |
|---|---|---|
| `comment_holds` | every comment not read, for good | the short record for about 6 hours, in hourly pieces that are dropped whole; then ClickHouse alone |
| `content_items`, `analyses`, `entity_mentions` | for good | comments: about a day after every route is done and ClickHouse has text and result. Posts stay |
| `content_index` | for good | comments: about 100 bytes for 30 days (key, text hash, day, author, flags), so nothing is paid twice and the bot scores keep working. After that `item_analysis` in ClickHouse is asked before paying |
| `comment_ranks` | every comment | each post's best 100 |
| `past_readings` | November's readings | goes about mid-January, with the owner's yes |

- **Why 6 hours and not at once:** most top comments are read within minutes of their first sighting. With the text still here, live reading never waits for ClickHouse, and an outage there stops nothing.
- **One that climbs later** is fetched by its ID. Not found yet: it stays on the ranking's work list.
- **Other readers of `comment_holds`:** keyword discovery and a new tracked name read ClickHouse (names are matched here and never sent in a query). The commenter counts come from `audience_comments`, "left out" from the daily counts, and a picture's time is stored with its job.
- **A post that gets another ID** finds its comments in `comment_ranks` today. With only the best 100 there, the others come from ClickHouse.

## Proof before each deletion

The IDs of a piece are asked in ClickHouse and the texts compared here; for a comment that was read, its result must be there too. One missing or different, or no answer: the piece stays, with an alert. Logs hold counts only.

A lookup reads at least 8,192 rows for each ID and part of the table, as that is sorted by ID. So IDs are asked in sorted batches: in a test table of 6.75 million rows, 100 scattered IDs read 3.5 million rows and 5,000 read about the whole table, in 0.8 seconds with 2 threads.

## Steps

1. The count `sb-analysis comments stored` ([runbook](../runbooks/analysis.md)): how long after their text comments set aside are still read, and how much of the ranking is ever used. It decides the 6 hours and the 100.
2. The lookup `sb-analysis comments archived` (the same runbook): whether ClickHouse has the comments set aside with the same text, and how soon. It changes nothing. The hourly table uses the same lookup as its proof.
3. `analysis.comments.short_holds` on (29 December). The new table uses the same short record.
4. Built and switched off: the hourly table with fetching by ID; removing what was read; the shorter ranking; reading older comments back when the share goes up.
5. After the pilot has started (about 7 January), one at a time, the first of them comparing only for a day.
6. Last, the old `comment_holds`: its IDs are proven in ClickHouse, then the table is dropped, which gives its disk back at once.

## What is lost

- **The second copy.** ClickHouse is copied weekly and Kafka keeps 7 days, which covers the gap only just. A daily copy of `comments` and `item_analysis` comes before the first deletion.
- Reading old comments again with another model or topic list first needs a fetch from ClickHouse.
- Merging two topics or names no longer changes old comments here. ClickHouse never had those changes, so the portal sees no difference.
