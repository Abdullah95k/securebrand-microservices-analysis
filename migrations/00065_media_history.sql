-- +goose NO TRANSACTION
-- +goose Up
-- The pictures and videos of old posts and comments go after those of new
-- ones, however long the new ones have waited (25 Dec 2026): the media worker
-- marks a file as history when it finds its post or comment to be
-- (analysis.history.after), and the claims take the unmarked ones first.
-- Additions only; media_jobs_turns_idx (00064) gives way to the same index
-- without the old files. Built concurrently: the table is live. A concurrent
-- build that fails leaves an invalid index behind: dropping any first lets a
-- retry build it again.
ALTER TABLE analysis.media_jobs ADD COLUMN IF NOT EXISTS history boolean NOT NULL DEFAULT false;
DROP INDEX CONCURRENTLY IF EXISTS analysis.media_jobs_new_turns_idx;
CREATE INDEX CONCURRENTLY media_jobs_new_turns_idx
    ON analysis.media_jobs (platform, (CASE WHEN role IN ('profile_picture', 'banner') THEN 1 ELSE 0 END), received_at DESC)
    WHERE state = 'pending' AND NOT history;
DROP INDEX CONCURRENTLY IF EXISTS analysis.media_jobs_new_due_idx;
CREATE INDEX CONCURRENTLY media_jobs_new_due_idx
    ON analysis.media_jobs (delete_after) WHERE state = 'pending' AND NOT history;
DROP INDEX CONCURRENTLY IF EXISTS analysis.media_jobs_old_due_idx;
CREATE INDEX CONCURRENTLY media_jobs_old_due_idx
    ON analysis.media_jobs (delete_after) WHERE state = 'pending' AND history;
DROP INDEX CONCURRENTLY IF EXISTS analysis.media_jobs_turns_idx;

-- +goose Down
CREATE INDEX CONCURRENTLY IF NOT EXISTS media_jobs_turns_idx
    ON analysis.media_jobs (platform, (CASE WHEN role IN ('profile_picture', 'banner') THEN 1 ELSE 0 END), received_at DESC)
    WHERE state = 'pending';
DROP INDEX CONCURRENTLY IF EXISTS analysis.media_jobs_old_due_idx;
DROP INDEX CONCURRENTLY IF EXISTS analysis.media_jobs_new_due_idx;
DROP INDEX CONCURRENTLY IF EXISTS analysis.media_jobs_new_turns_idx;
ALTER TABLE analysis.media_jobs DROP COLUMN IF EXISTS history;
