-- +goose Up
-- Posts are read with what their pictures and videos show
-- (analysis.media_context, off by default; 2 January 2027, with the
-- platform). Additions only; nothing is rewritten.

-- Posts that wait for their pictures and videos: a work list, one row a post
-- for at most some days. kind:
--   first:   not read yet; its queue entry waits until "until";
--   no_text: without a word of its own, so not in the queue: read once one of
--            its files was;
--   late:    read without them: read once more when they come, if they add
--            something;
--   again:   queued for that; the row stays so it happens once.
CREATE TABLE IF NOT EXISTS analysis.media_waits (
    content_id text PRIMARY KEY,
    created_at timestamptz NOT NULL,
    platform   text NOT NULL,
    kind       text NOT NULL CHECK (kind IN ('first', 'no_text', 'late', 'again')),
    -- How many pictures and videos the post names.
    files      smallint NOT NULL DEFAULT 0,
    since      timestamptz NOT NULL DEFAULT now(),
    until      timestamptz NOT NULL
);
CREATE INDEX IF NOT EXISTS media_waits_kind_idx ON analysis.media_waits (kind, until);

-- How many of the post's pictures and videos a reading saw (of a comment: its
-- post's). NULL: it wasn't given any, by the settings.
ALTER TABLE analysis.analyses ADD COLUMN IF NOT EXISTS media_seen smallint;
-- The same for a request's items, in content_ids order, until its answer is in.
ALTER TABLE analysis.provider_requests ADD COLUMN IF NOT EXISTS media_seen smallint[];

-- +goose Down
ALTER TABLE analysis.provider_requests DROP COLUMN IF EXISTS media_seen;
ALTER TABLE analysis.analyses DROP COLUMN IF EXISTS media_seen;
DROP TABLE IF EXISTS analysis.media_waits;
