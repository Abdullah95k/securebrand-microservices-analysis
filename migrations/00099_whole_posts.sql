-- A post is read once, when everything that belongs to it is there (the
-- owner's D-234, 2 January 2027; analysis.media_context). A waiting post keeps
-- the names of its files, whether a client is concerned (it waits a shorter
-- time, and its files go first), and until when the rest of the post itself is
-- expected: Instagram's list shows the first picture only, and a YouTube video
-- comes with its title before its description.
--
-- media_never: the files that a post or comment names and that its collector
-- will never store (contracts v1.24.0, DELETE_REASON_NEVER_STORED). It can say
-- so before the post is here. Kept a week (Store.EndMediaWaits).
--
-- Additions only.

-- +goose Up
ALTER TABLE analysis.media_waits ADD COLUMN IF NOT EXISTS media_ids text[] NOT NULL DEFAULT '{}';
ALTER TABLE analysis.media_waits ADD COLUMN IF NOT EXISTS client boolean NOT NULL DEFAULT false;
ALTER TABLE analysis.media_waits ADD COLUMN IF NOT EXISTS rest_until timestamptz;
CREATE TABLE IF NOT EXISTS analysis.media_never (
    media_id text PRIMARY KEY,
    platform text NOT NULL,
    at       timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS media_never_at_idx ON analysis.media_never (at);

-- +goose Down
DROP TABLE IF EXISTS analysis.media_never;
ALTER TABLE analysis.media_waits DROP COLUMN IF EXISTS rest_until;
ALTER TABLE analysis.media_waits DROP COLUMN IF EXISTS client;
ALTER TABLE analysis.media_waits DROP COLUMN IF EXISTS media_ids;
