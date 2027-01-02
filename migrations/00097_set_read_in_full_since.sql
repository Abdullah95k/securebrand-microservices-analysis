-- +goose Up
-- The set read in full (analysis.comments.full): what is needed to know that
-- every comment of a post was read, also after the ones set aside have left for
-- ClickHouse (analysis.comments.pieces.drop). Two small tables; additions only.

-- From when on all comments of an account or a post of the set are known here:
-- noted when it is first looked through. The account's ID as on the topics, so
-- an erasure takes it out.
CREATE TABLE IF NOT EXISTS analysis.full_read_from (
    key   text PRIMARY KEY,
    since timestamptz NOT NULL
);

-- Posts of the set with comments that nobody will read, because they were too
-- old before the set's money reached them: none published until then counts as
-- read in full.
CREATE TABLE IF NOT EXISTS analysis.full_read_gaps (
    post_id text PRIMARY KEY,
    until   timestamptz NOT NULL
);

-- +goose Down
DROP TABLE IF EXISTS analysis.full_read_gaps;
DROP TABLE IF EXISTS analysis.full_read_from;
