-- +goose Up
-- The set read in full (analysis.comments.full.fetch): comments of an account or
-- a post that aren't here any more, or never were, are looked for in ClickHouse
-- once for each. Additions only.

-- A search goes month by month from the newest, in each by platform and ID, for
-- all the accounts and posts that were new when it began. One at a time.
CREATE TABLE IF NOT EXISTS analysis.full_read_searches (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    since      timestamptz NOT NULL,          -- comments published from then on
    month      date        NOT NULL,          -- its first day
    platform   text        NOT NULL DEFAULT '',
    after_id   text        NOT NULL DEFAULT '', -- the last ID looked up; '' once it is done
    looked     bigint      NOT NULL DEFAULT 0, -- comments found there
    known      bigint      NOT NULL DEFAULT 0, -- of them, read before, or deleted
    missing    bigint      NOT NULL DEFAULT 0, -- of them, gone from there in between
    read       bigint      NOT NULL DEFAULT 0, -- of them, put in the queue
    started_at timestamptz NOT NULL DEFAULT now(),
    done_at    timestamptz
);

-- Which search looks for an account's or a post's comments, and when one ended.
ALTER TABLE analysis.full_read_from
    ADD COLUMN IF NOT EXISTS search_id   bigint,
    ADD COLUMN IF NOT EXISTS searched_at timestamptz;

-- +goose Down
ALTER TABLE analysis.full_read_from
    DROP COLUMN IF EXISTS searched_at,
    DROP COLUMN IF EXISTS search_id;
DROP TABLE IF EXISTS analysis.full_read_searches;
