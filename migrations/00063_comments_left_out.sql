-- +goose NO TRANSACTION
-- +goose Up
-- Comments of the sample held unread because the analysis queue was full
-- (analysis.backpressure.hold_comments, 25 Dec 2026): they are counted, so
-- what was left out can be said, and can be read later. Additions only.
ALTER TABLE analysis.comment_holds ADD COLUMN IF NOT EXISTS left_out boolean NOT NULL DEFAULT false;
-- Built concurrently: ingest writes to the table all the time. A concurrent
-- build that fails leaves an invalid index behind: dropping any first lets a
-- retry build it again.
DROP INDEX CONCURRENTLY IF EXISTS analysis.comment_holds_left_out_idx;
CREATE INDEX CONCURRENTLY comment_holds_left_out_idx
    ON analysis.comment_holds (platform, created_at DESC) WHERE left_out AND read_at IS NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS analysis.comment_holds_left_out_idx;
ALTER TABLE analysis.comment_holds DROP COLUMN IF EXISTS left_out;
