-- +goose Up
-- The old comments that wait for a reading go back to those held unread
-- (analysis.comments.old_waiting; the master, 2 January 2027).
--
-- is_old: a comment that waited as an old one. While old ones wait for room it
-- isn't fetched from ClickHouse to be read as one of its post's top ones, each
-- time its post is ranked. An addition only; an older version leaves it false.
ALTER TABLE analysis.comment_ranks ADD COLUMN IF NOT EXISTS is_old boolean NOT NULL DEFAULT false;

-- One row for each pass over the list, counts only.
CREATE TABLE IF NOT EXISTS analysis.old_comment_passes (
    started_at timestamptz PRIMARY KEY,
    set_aside  boolean NOT NULL,            -- false: it only counted
    after_id   text NOT NULL DEFAULT '',    -- the last ID looked at
    comments   bigint NOT NULL DEFAULT 0,   -- old comments waiting
    pages      bigint NOT NULL DEFAULT 0,   -- of them: stay for their page
    named      bigint NOT NULL DEFAULT 0,   -- stay for a name or a brand in them
    busy       bigint NOT NULL DEFAULT 0,   -- stay now: on their way, read before, or a picture waits
    there      bigint NOT NULL DEFAULT 0,   -- ClickHouse has them
    other      bigint NOT NULL DEFAULT 0,   -- it has another text: they stay
    missing    bigint NOT NULL DEFAULT 0,   -- it doesn't have them: they stay
    moved      bigint NOT NULL DEFAULT 0,   -- went back to those held
    ended_at   timestamptz
);

-- +goose Down
DROP TABLE IF EXISTS analysis.old_comment_passes;
ALTER TABLE analysis.comment_ranks DROP COLUMN IF EXISTS is_old;
