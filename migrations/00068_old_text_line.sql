-- +goose NO TRANSACTION
-- +goose Up
-- The separate line for old text (analysis.history.line, off by default; 26
-- Dec 2026, with the platform): old posts and comments paid from an amount a
-- day and a total of their own, beside the day's budget. A request paid from
-- it carries the mark, so the total is counted from the requests themselves
-- and outlives a restart and the day. A default, so adding it rewrites
-- nothing. Additions only.
ALTER TABLE analysis.provider_requests ADD COLUMN IF NOT EXISTS old_line boolean NOT NULL DEFAULT false;
DROP INDEX CONCURRENTLY IF EXISTS analysis.provider_requests_old_line_idx;
CREATE INDEX CONCURRENTLY provider_requests_old_line_idx ON analysis.provider_requests (created_at) WHERE old_line;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS analysis.provider_requests_old_line_idx;
ALTER TABLE analysis.provider_requests DROP COLUMN IF EXISTS old_line;
