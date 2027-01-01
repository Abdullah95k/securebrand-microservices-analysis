-- +goose Up
-- A small copy of some of a trial's pictures (00084), for the page on which a
-- person says how well each model read the writing ("sb-analysis models sheet
-- --writing"). A collector deletes its file soon after the paid reading, so
-- the page can't rely on it. "sb-analysis models clear" empties the column,
-- within 7 days (D-147); an erased picture takes its copy with it.
ALTER TABLE analysis.model_trial_pictures ADD COLUMN copy bytea;

-- +goose Down
ALTER TABLE analysis.model_trial_pictures DROP COLUMN copy;
