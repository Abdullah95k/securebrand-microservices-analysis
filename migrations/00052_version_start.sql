-- +goose Up
-- A new item's or media file's analysis version starts from the time, in
-- minutes since 1970 (about 29 million in 2026), not from 0 or 1, and grows
-- by one with every re-analysis as before. Consumers keep the highest
-- version of an item (the contract). The counter lives only here, and the
-- database of December 2026 is a new one: counted from 1 again, a new
-- reading of an item read in November would lose to the old one. Started
-- from the time it always wins, also after another loss, after a restore of
-- an older backup, and when an item's row had been deleted here.
-- Rows already stored keep their versions.
ALTER TABLE analysis.content_index
    ALTER COLUMN analysis_version SET DEFAULT floor(extract(epoch FROM now()) / 60)::integer;
ALTER TABLE analysis.media_analyses
    ALTER COLUMN version SET DEFAULT floor(extract(epoch FROM now()) / 60)::integer;

-- +goose Down
ALTER TABLE analysis.media_analyses ALTER COLUMN version SET DEFAULT 1;
ALTER TABLE analysis.content_index ALTER COLUMN analysis_version SET DEFAULT 0;
