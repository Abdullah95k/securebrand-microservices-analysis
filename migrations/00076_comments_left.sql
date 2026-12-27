-- +goose Up
-- Comments that were read may go once ClickHouse is proven to have them and
-- their readings (the owner, 27 Dec 2026; docs/design/comments-kept.md).
-- Additions only; nothing is deleted by this.

-- text_key is a text's 64-bit key, without its case and the width of its
-- spaces: two comments with one key say the same.
-- +goose StatementBegin
CREATE FUNCTION analysis.text_key(t text) RETURNS bigint LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS
$$ SELECT ('x' || left(md5(lower(btrim(regexp_replace(t, '\s+', ' ', 'g')))), 16))::bit(64)::bigint $$;
-- +goose StatementEnd

-- What is still needed of a comment that was read and has left is kept in its
-- row of the comment network, which every comment has, read or not, for
-- audience.keep_days: 16 bytes more, and nothing for a comment not read.
-- read_text is its text's key (NULL: it wasn't read, or is still here), so
-- that it isn't paid for again when it comes again; read_thread is its post's
-- hash. read_flags, for the bot scores and the audience mix: bits 0 to 4 the
-- Iraqi hour it was written in, 32 formulaic, 64 spammy, 128 its post is known
-- here, 256 within a minute of it, 512 a text of 30 characters and 5 words,
-- 1024 one of 15 characters; from bit 16 on the language the AI read (a code
-- of language_values).
ALTER TABLE analysis.audience_comments
    ADD COLUMN read_text bigint, ADD COLUMN read_thread integer, ADD COLUMN read_flags integer;

-- The same memory, of the text alone and for two weeks, of a comment without
-- such a row (its writer isn't known, or is the page itself), or whose row is
-- soon rolled into the months. comment_key is the ID's hash, as there.
CREATE TABLE analysis.comments_left (
    comment_key bigint PRIMARY KEY,
    text_key    bigint NOT NULL,
    left_on     date NOT NULL
);
CREATE INDEX comments_left_day_idx ON analysis.comments_left USING brin (left_on) WITH (autosummarize = on);

-- The part of each daily total that comes from comments that have left. A day
-- worked out again is this part and what is still here (RecomputeDay).
CREATE TABLE analysis.rollup_entity_daily_left (LIKE analysis.rollup_entity_daily INCLUDING ALL);
CREATE TABLE analysis.rollup_entity_topic_daily_left (LIKE analysis.rollup_entity_topic_daily INCLUDING ALL);
CREATE TABLE analysis.rollup_topic_daily_left (LIKE analysis.rollup_topic_daily INCLUDING ALL);
CREATE TABLE analysis.rollup_source_daily_left (LIKE analysis.rollup_source_daily INCLUDING ALL);
CREATE TABLE analysis.rollup_flag_daily_left (LIKE analysis.rollup_flag_daily INCLUDING ALL);

-- How many comments that have left carried a topic, by the day they were read;
-- without the readings taken over (analyses.taken_from), which are no new use.
CREATE TABLE analysis.topic_uses_left (
    topic text NOT NULL,
    day   date NOT NULL,
    items bigint NOT NULL,
    PRIMARY KEY (topic, day)
);

-- A comment that was read and has left: its post's ranking doesn't fetch it.
ALTER TABLE analysis.comment_ranks ADD COLUMN was_read boolean NOT NULL DEFAULT false;

-- One row per pass over the comments that were read: how far it has come, for
-- the next run or another pod to go on, and what it found. there: ClickHouse has
-- the comment and its reading; no_comment and no_reading: it lacks one, and the
-- comment stays. recent and recent_open are the same count, of all and of those
-- that stay, for the comments of the last three days alone: the older ones that
-- stay are asked for again in every pass.
CREATE TABLE analysis.read_comment_passes (
    started_at  timestamptz PRIMARY KEY,
    after_id    text NOT NULL DEFAULT '',
    comments    bigint NOT NULL DEFAULT 0,
    there       bigint NOT NULL DEFAULT 0,
    no_comment  bigint NOT NULL DEFAULT 0,
    no_reading  bigint NOT NULL DEFAULT 0,
    recent      bigint NOT NULL DEFAULT 0,
    recent_open bigint NOT NULL DEFAULT 0,
    gone        bigint NOT NULL DEFAULT 0,
    ended_at    timestamptz
);

-- +goose Down
DROP TABLE analysis.read_comment_passes;
ALTER TABLE analysis.comment_ranks DROP COLUMN was_read;
DROP TABLE analysis.topic_uses_left;
DROP TABLE analysis.rollup_flag_daily_left;
DROP TABLE analysis.rollup_source_daily_left;
DROP TABLE analysis.rollup_topic_daily_left;
DROP TABLE analysis.rollup_entity_topic_daily_left;
DROP TABLE analysis.rollup_entity_daily_left;
DROP TABLE analysis.comments_left;
ALTER TABLE analysis.audience_comments DROP COLUMN read_flags, DROP COLUMN read_thread, DROP COLUMN read_text;
DROP FUNCTION analysis.text_key(text);
