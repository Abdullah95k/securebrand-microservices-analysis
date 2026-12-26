-- +goose Up
-- A topic that few texts carry can rest (analysis.topics.rest, off by
-- default; 26 Dec 2026, with the platform): off the list that every request
-- carries, as a candidate again, until enough new texts propose it. rested_at
-- says since when. Its name, its ID and the stored readings stay.
-- Additions only.
ALTER TABLE analysis.topics ADD COLUMN IF NOT EXISTS rested_at timestamptz;

-- +goose Down
ALTER TABLE analysis.topics DROP COLUMN IF EXISTS rested_at;
