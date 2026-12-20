-- +goose Up
-- A media file's analysis version (contract: analysis_version grows with
-- every re-analysis, and consumers keep the highest). A re-analysis adds
-- one, and so does republishing the file's record under an erased
-- account's replacement ID (D-098 E2). Existing rows are version 1, as
-- published.
ALTER TABLE analysis.media_analyses ADD COLUMN version integer NOT NULL DEFAULT 1;

-- +goose Down
ALTER TABLE analysis.media_analyses DROP COLUMN version;
