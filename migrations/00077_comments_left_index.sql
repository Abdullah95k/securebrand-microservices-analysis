-- +goose NO TRANSACTION
-- +goose Up
-- The comments that were read and have left, by day, for the bot scores and
-- the audience mix: without it each run would read the whole comment network.
-- A range index, so it stays small whatever share of the comments is read, and
-- noting one that has left needs no new entry in the table's other indexes.
-- CONCURRENTLY, so the intake goes on; dropped first, in case an earlier try
-- was cut short.
DROP INDEX CONCURRENTLY IF EXISTS analysis.audience_comments_read_idx;
CREATE INDEX CONCURRENTLY audience_comments_read_idx
    ON analysis.audience_comments USING brin (day) WITH (autosummarize = on) WHERE read_text IS NOT NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS analysis.audience_comments_read_idx;
