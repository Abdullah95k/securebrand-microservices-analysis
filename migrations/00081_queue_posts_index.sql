-- +goose NO TRANSACTION
-- +goose Up
-- The posts waiting for analysis, to count them alone
-- (analysis.backpressure.max_waiting_posts): in the queue a post names itself
-- or nothing as its thread. Built concurrently: the queue is written to all
-- the time. A concurrent build that fails leaves an invalid index behind:
-- dropping any first lets a retry build it again.
DROP INDEX CONCURRENTLY IF EXISTS analysis.analysis_queue_posts_idx;
CREATE INDEX CONCURRENTLY analysis_queue_posts_idx
    ON analysis.analysis_queue (route) WHERE thread_id IS NULL OR thread_id = content_id;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS analysis.analysis_queue_posts_idx;
