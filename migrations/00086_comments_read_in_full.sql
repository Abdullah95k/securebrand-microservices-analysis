-- +goose NO TRANSACTION
-- +goose Up
-- Every comment of a chosen set is read (analysis.comments.full, off by
-- default; 30 Dec 2026, with the platform). Additions only.

-- The set: accounts, whose posts' comments are all read, and single posts.
-- Filled by "sb-analysis full-read add"; it says nothing about whom it is for.
CREATE TABLE IF NOT EXISTS analysis.full_read_set (
    key       text PRIMARY KEY,
    kind      text NOT NULL CHECK (kind IN ('account', 'post')),
    -- The account its comments are looked for under: the key itself, or the
    -- post's, once the post is here.
    source_id text,
    added_at  timestamptz NOT NULL DEFAULT now()
);

-- Its comments that were set aside unread, waiting for their turn: a work
-- list (their text stays in comment_holds), emptied as they are queued.
CREATE TABLE IF NOT EXISTS analysis.full_read_waiting (
    content_id text PRIMARY KEY,
    source_id  text NOT NULL,
    post_id    text NOT NULL,
    created_at timestamptz NOT NULL
);
CREATE INDEX IF NOT EXISTS full_read_waiting_newest_idx ON analysis.full_read_waiting (created_at DESC);
CREATE INDEX IF NOT EXISTS full_read_waiting_post_idx ON analysis.full_read_waiting (post_id, created_at DESC);

-- The requests that the set's own money paid (analysis.comments.full.line),
-- as old_line marks those of the line for old text. A default, so adding it
-- rewrites nothing.
ALTER TABLE analysis.provider_requests ADD COLUMN IF NOT EXISTS full_line boolean NOT NULL DEFAULT false;
DROP INDEX CONCURRENTLY IF EXISTS analysis.provider_requests_full_line_idx;
CREATE INDEX CONCURRENTLY provider_requests_full_line_idx ON analysis.provider_requests (created_at) WHERE full_line;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS analysis.provider_requests_full_line_idx;
ALTER TABLE analysis.provider_requests DROP COLUMN IF EXISTS full_line;
DROP TABLE IF EXISTS analysis.full_read_waiting;
DROP TABLE IF EXISTS analysis.full_read_set;
