-- +goose NO TRANSACTION
-- +goose Up
-- A page's own picture in front of all commenters' pictures
-- (analysis.media.pages_first, off by default; 26 Dec 2026, with the
-- platform). page marks a waiting profile picture or banner whose account
-- has a stored item: known as it is announced, or once the account's first
-- post is stored. The index holds only those, so a claim asks for one at
-- almost no cost.
-- A default, so adding the column rewrites nothing. Additions only.
ALTER TABLE analysis.media_jobs ADD COLUMN IF NOT EXISTS page boolean NOT NULL DEFAULT false;
DROP INDEX CONCURRENTLY IF EXISTS analysis.media_jobs_page_idx;
CREATE INDEX CONCURRENTLY media_jobs_page_idx ON analysis.media_jobs (not_before) WHERE state = 'pending' AND page;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS analysis.media_jobs_page_idx;
ALTER TABLE analysis.media_jobs DROP COLUMN IF EXISTS page;
