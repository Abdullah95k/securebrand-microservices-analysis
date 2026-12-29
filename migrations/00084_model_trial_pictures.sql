-- +goose Up
-- The pictures of "sb-analysis models" (00083): what several models see in
-- the same ones. A picture's row goes with its file's job, so an erasure that
-- removes a picture removes these too. The files themselves aren't kept.
CREATE TABLE analysis.model_trial_pictures (
    run      text NOT NULL,
    media_id text NOT NULL REFERENCES analysis.media_jobs (media_id) ON DELETE CASCADE,
    -- Its number in the run, drawn at random (model_trial_requests.request).
    request  integer NOT NULL,
    PRIMARY KEY (run, media_id),
    UNIQUE (run, request)
);
-- Deleting a job looks its pictures up by the ID alone.
CREATE INDEX model_trial_pictures_media ON analysis.model_trial_pictures (media_id);

CREATE TABLE analysis.model_trial_picture_readings (
    run      text NOT NULL,
    way      text NOT NULL,
    pass     smallint NOT NULL,
    media_id text NOT NULL,
    result   jsonb NOT NULL,
    PRIMARY KEY (run, way, pass, media_id),
    FOREIGN KEY (run, media_id) REFERENCES analysis.model_trial_pictures (run, media_id) ON DELETE CASCADE
);

-- +goose Down
DROP TABLE analysis.model_trial_picture_readings;
DROP TABLE analysis.model_trial_pictures;
