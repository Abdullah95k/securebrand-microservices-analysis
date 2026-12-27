-- +goose Up
-- Comments set aside may go once ClickHouse is proven to have them (the
-- owner, 27 Dec 2026; docs/design/comments-kept.md). Additions only; nothing
-- is dropped by this.
--
-- comment_hold_pieces: what became of each piece of analysis.comment_holds
-- whose time is over. Of the comments looked up in ClickHouse: same (it has
-- this very text), newer (it has a later record of it), other (another text),
-- missing. moved: those it didn't have, put in the newest piece, so that they
-- are looked up again. detached_at is set and dropped_at not while the piece
-- is on its way out. left_out: the dropped ones of the sample that had no room
-- in the queue, by platform (sb-analysis stats).
CREATE TABLE IF NOT EXISTS analysis.comment_hold_pieces (
    piece       timestamptz PRIMARY KEY,
    checked_at  timestamptz NOT NULL,
    comments    bigint NOT NULL,
    same        bigint NOT NULL,
    newer       bigint NOT NULL,
    other       bigint NOT NULL,
    missing     bigint NOT NULL,
    moved       bigint NOT NULL DEFAULT 0,
    detached_at timestamptz,
    dropped_at  timestamptz,
    dropped     bigint,
    left_out    jsonb NOT NULL DEFAULT '{}'
);

-- comment_fetches: comments among their post's top ones that aren't here, to
-- be fetched from ClickHouse by their ID and read. tries counts the times it
-- didn't have them.
CREATE TABLE IF NOT EXISTS analysis.comment_fetches (
    content_id text PRIMARY KEY,
    since      timestamptz NOT NULL DEFAULT now(),
    next_at    timestamptz NOT NULL DEFAULT now(),
    tries      integer NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS comment_fetches_next_idx ON analysis.comment_fetches (next_at);

-- When the comment a waiting picture belongs to was published, kept with the
-- picture's job once the comment is gone.
ALTER TABLE analysis.media_jobs ADD COLUMN IF NOT EXISTS owner_created_at timestamptz;

-- +goose Down
ALTER TABLE analysis.media_jobs DROP COLUMN IF EXISTS owner_created_at;
DROP TABLE IF EXISTS analysis.comment_fetches;
DROP TABLE IF EXISTS analysis.comment_hold_pieces;
