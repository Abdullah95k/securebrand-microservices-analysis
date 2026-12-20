-- +goose Up
-- Keyword variants are published on analysis.keyword_variants.v1 (contracts
-- v1.3.0), a compacted topic: when a keyword leaves the list, its key is
-- written with no value (a tombstone). An outbox record without a payload
-- is such a tombstone; the relay sends it with no value.
ALTER TABLE analysis.outbox ALTER COLUMN payload DROP NOT NULL;

-- The provider that made a keyword's latest variants, for the published
-- record's provenance (the model and prompt version are already kept).
ALTER TABLE analysis.keywords ADD COLUMN provider text;

-- +goose Down
-- Fails while a tombstone still waits in the outbox: let the relay send it
-- first (nothing is deleted to make the column NOT NULL again).
ALTER TABLE analysis.keywords DROP COLUMN provider;
ALTER TABLE analysis.outbox ALTER COLUMN payload SET NOT NULL;
