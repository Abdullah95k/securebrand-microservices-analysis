-- +goose NO TRANSACTION
-- +goose Up
-- The new posts waiting for analysis, so a batch round finds the short ones
-- on the comment route without reading the comments waiting there
-- (analysis.batch.posts_first): in the queue a post names itself or nothing
-- as its thread, and priorities 0 and 1 are the live ones. Built
-- concurrently: the queue is written to all the time. A concurrent build that
-- fails leaves an invalid index behind: dropping any first lets a retry build
-- it again.
DROP INDEX CONCURRENTLY IF EXISTS analysis.analysis_queue_live_posts_idx;
CREATE INDEX CONCURRENTLY analysis_queue_live_posts_idx
    ON analysis.analysis_queue (lane, route) WHERE priority <= 1 AND (thread_id IS NULL OR thread_id = content_id);

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS analysis.analysis_queue_live_posts_idx;
