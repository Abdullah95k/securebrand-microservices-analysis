-- +goose NO TRANSACTION
-- +goose Up
-- The order of the old posts and comments that wait (26 Dec 2026, with the
-- platform): posts first, then the comments of the sample, then the other
-- comments, each the newest published first, the platforms taking turns
-- (analysis.history.newest_first, off by default). The reading queue gets
-- each entry's place in that order: 1 a post, 2 a comment of the sample, 3
-- another comment, 0 not worked out yet (queued before this). A default, so
-- adding it rewrites nothing; while the switch is on, a throttled backfill
-- gives the entries already waiting theirs. Additions only.
ALTER TABLE analysis.analysis_queue ADD COLUMN IF NOT EXISTS old_order smallint NOT NULL DEFAULT 0;

-- The claim by that order. Built concurrently: the queue is live and holds
-- millions of rows. A concurrent build that fails leaves an invalid index
-- behind: dropping any first lets a retry build it again.
DROP INDEX CONCURRENTLY IF EXISTS analysis.analysis_queue_old_idx;
CREATE INDEX CONCURRENTLY analysis_queue_old_idx
    ON analysis.analysis_queue (route, old_order, (split_part(content_id, ':', 1)), created_at DESC)
    WHERE lane = 'batch' AND priority = 3;

-- The embeddings' queue knows its old items: new ones go first, and
-- analysis.embed.skip_old leaves the old ones waiting here, unembedded, for
-- as long as it is on. The ones already waiting are told by their age when
-- they were queued.
ALTER TABLE analysis.embed_queue ADD COLUMN IF NOT EXISTS old boolean NOT NULL DEFAULT false;
UPDATE analysis.embed_queue SET old = true WHERE NOT old AND created_at < enqueued_at - interval '3 days';
DROP INDEX CONCURRENTLY IF EXISTS analysis.embed_queue_new_idx;
CREATE INDEX CONCURRENTLY embed_queue_new_idx ON analysis.embed_queue (enqueued_at) WHERE NOT old;
DROP INDEX CONCURRENTLY IF EXISTS analysis.embed_queue_old_idx;
CREATE INDEX CONCURRENTLY embed_queue_old_idx ON analysis.embed_queue (created_at DESC) WHERE old;
DROP INDEX CONCURRENTLY IF EXISTS analysis.embed_queue_due_idx;

-- +goose Down
CREATE INDEX CONCURRENTLY IF NOT EXISTS embed_queue_due_idx ON analysis.embed_queue (enqueued_at);
DROP INDEX CONCURRENTLY IF EXISTS analysis.embed_queue_old_idx;
DROP INDEX CONCURRENTLY IF EXISTS analysis.embed_queue_new_idx;
ALTER TABLE analysis.embed_queue DROP COLUMN IF EXISTS old;
DROP INDEX CONCURRENTLY IF EXISTS analysis.analysis_queue_old_idx;
ALTER TABLE analysis.analysis_queue DROP COLUMN IF EXISTS old_order;
