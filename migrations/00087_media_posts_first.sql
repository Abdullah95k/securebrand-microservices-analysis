-- +goose NO TRANSACTION
-- +goose Up
-- Files of posts and comments go before every account's own picture
-- (1 Jan 2027). Each has its own order by deadline now: among a million
-- commenters' pictures a claim would read past all those due earlier. They
-- take the place of media_jobs_new_due_idx and media_jobs_old_due_idx
-- (00065), which only the order before this one used. An older version still
-- works without these, only slower. Built concurrently: the table is live. A
-- concurrent build that fails leaves an invalid index behind: dropping any
-- first lets a retry build it again.
DROP INDEX CONCURRENTLY IF EXISTS analysis.media_jobs_posts_due_idx;
CREATE INDEX CONCURRENTLY media_jobs_posts_due_idx
    ON analysis.media_jobs (history, delete_after)
    WHERE state = 'pending' AND (CASE WHEN role IN ('profile_picture', 'banner') THEN 1 ELSE 0 END) = 0;
DROP INDEX CONCURRENTLY IF EXISTS analysis.media_jobs_accounts_due_idx;
CREATE INDEX CONCURRENTLY media_jobs_accounts_due_idx
    ON analysis.media_jobs (delete_after)
    WHERE state = 'pending' AND (CASE WHEN role IN ('profile_picture', 'banner') THEN 1 ELSE 0 END) = 1;
DROP INDEX CONCURRENTLY IF EXISTS analysis.media_jobs_new_due_idx;
DROP INDEX CONCURRENTLY IF EXISTS analysis.media_jobs_old_due_idx;

-- +goose Down
CREATE INDEX CONCURRENTLY IF NOT EXISTS media_jobs_new_due_idx
    ON analysis.media_jobs (delete_after) WHERE state = 'pending' AND NOT history;
CREATE INDEX CONCURRENTLY IF NOT EXISTS media_jobs_old_due_idx
    ON analysis.media_jobs (delete_after) WHERE state = 'pending' AND history;
DROP INDEX CONCURRENTLY IF EXISTS analysis.media_jobs_accounts_due_idx;
DROP INDEX CONCURRENTLY IF EXISTS analysis.media_jobs_posts_due_idx;
