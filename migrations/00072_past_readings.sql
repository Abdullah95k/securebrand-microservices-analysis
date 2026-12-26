-- +goose Up
-- Readings from before this database began (it started empty on 23 December
-- 2026): the AI had read some 3.2 million posts and comments in November,
-- and the platform's ClickHouse holds what it said. "sb-analysis
-- past-readings copy" copies them here, one per item, once. A waiting post
-- or comment with the same ID and the same input hash then takes its past
-- reading instead of being sent to the AI again (analysis.past_readings).
-- Additions only.
CREATE TABLE analysis.past_readings (
    content_id       text PRIMARY KEY,
    -- What was read: the same hash as content_index.text_hash.
    input_hash       bytea NOT NULL,
    source           text NOT NULL,        -- where it was copied from: archive
    source_version   bigint NOT NULL,      -- its analysis_version there
    route            text NOT NULL,
    lane             text NOT NULL,
    provider         text NOT NULL,
    model            text NOT NULL,
    prompt_version   text NOT NULL,
    taxonomy_version text NOT NULL,
    schema_version   text NOT NULL,
    fallback         boolean NOT NULL,
    analyzed_at      timestamptz NOT NULL,
    result           jsonb NOT NULL,       -- as analyses.result
    copied_at        timestamptz NOT NULL DEFAULT now(),
    taken_at         timestamptz           -- when an item took it
);

-- A reading an item took: where from and when. NULL: read by the AI for this
-- database. analyzed_at stays when the AI read it.
ALTER TABLE analysis.analyses ADD COLUMN taken_from text, ADD COLUMN taken_at timestamptz;

-- +goose Down
ALTER TABLE analysis.analyses DROP COLUMN IF EXISTS taken_from, DROP COLUMN IF EXISTS taken_at;
DROP TABLE IF EXISTS analysis.past_readings;
