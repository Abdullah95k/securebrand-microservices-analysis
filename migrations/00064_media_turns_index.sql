-- +goose NO TRANSACTION
-- +goose Up
-- New files take turns by platform (25 Dec 2026, analysis.media.recent_first):
-- a claim takes the newest pending file of the platform whose turn it is, and
-- the accounts' own pictures (profile pictures and banners) have a turn of
-- their own, so that Facebook's many commenters' pictures don't hold up the
-- pictures and videos of posts. The expression is the one ClaimNewestMedia
-- asks for. Built concurrently: the table is live. A concurrent build that
-- fails leaves an invalid index behind: dropping any first lets a retry build
-- it again.
DROP INDEX CONCURRENTLY IF EXISTS analysis.media_jobs_turns_idx;
CREATE INDEX CONCURRENTLY media_jobs_turns_idx
    ON analysis.media_jobs (platform, (CASE WHEN role IN ('profile_picture', 'banner') THEN 1 ELSE 0 END), received_at DESC)
    WHERE state = 'pending';

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS analysis.media_jobs_turns_idx;
