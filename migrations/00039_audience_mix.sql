-- +goose Up
-- Who comments on an account's posts, by country and language (owner
-- D-101, L5b; docs/master/location-plan.md section 5), on
-- analysis.audience_mix.v1 (contracts v1.12.0, compacted): each Iraq day,
-- from the comment network's rows (00038) for the window before it.
--
-- audience_mix_runs: one row per window (its end, an Iraq day): how far
-- the run got (cursor, the last page's number done) and when it finished.
-- A run goes a batch of pages at a time, so a restart carries on.
CREATE TABLE analysis.audience_mix_runs (
    window_end  date PRIMARY KEY,
    cursor      integer NOT NULL DEFAULT 0,
    started_at  timestamptz NOT NULL DEFAULT now(),
    finished_at timestamptz,
    accounts    integer NOT NULL DEFAULT 0
);

-- audience_languages: each commenter's main language in the current
-- window, from the comments the AI read; rebuilt at the start of each run,
-- so unlogged (lost in a crash, rebuilt by the next run).
CREATE UNLOGGED TABLE analysis.audience_languages (
    commenter integer PRIMARY KEY,
    value     text NOT NULL
);

-- What each account last went out as (its version, and a hash of the
-- record without its event ID, window_end, computed_at and provenance),
-- as for the locations. hash NULL: withdrawn (a tombstone went out); the
-- version stays, so an event ID ("<account>:<version>") is never used
-- twice. seen_window: the last window it had comments in; an account
-- without comments in a finished window is withdrawn. An erased
-- account's row is deleted.
CREATE TABLE analysis.audience_mix_published (
    account_id   text PRIMARY KEY,
    version      integer NOT NULL,
    hash         bytea,
    seen_window  date NOT NULL,
    published_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX audience_mix_published_seen ON analysis.audience_mix_published (seen_window) WHERE hash IS NOT NULL;

-- +goose Down
DROP TABLE IF EXISTS analysis.audience_mix_published;
DROP TABLE IF EXISTS analysis.audience_languages;
DROP TABLE IF EXISTS analysis.audience_mix_runs;
