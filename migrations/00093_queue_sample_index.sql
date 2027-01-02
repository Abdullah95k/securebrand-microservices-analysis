-- +goose NO TRANSACTION
-- +goose Up
-- The waiting comments of the sample, so a batch round finds them without
-- reading every other comment waiting (analysis.comments.sample_first):
-- old_order 2 is the sample, priorities 1 and 2 are new items on the batch
-- lane. Small: the sample alone. Built concurrently: the queue is written to
-- all the time. A concurrent build that fails leaves an invalid index behind:
-- dropping any first lets a retry build it again.
DROP INDEX CONCURRENTLY IF EXISTS analysis.analysis_queue_sample_idx;
CREATE INDEX CONCURRENTLY analysis_queue_sample_idx
    ON analysis.analysis_queue (lane, route, (split_part(content_id, ':', 1)), enqueued_at) WHERE priority IN (1, 2) AND old_order = 2;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS analysis.analysis_queue_sample_idx;
