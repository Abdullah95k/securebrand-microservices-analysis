-- +goose Up
-- The logo finder's test ("sb-analysis logos"; docs/design/logos.md): some of
-- our own stored pictures, and the places our own server found in them. A
-- picture's rows go with its file's job, so an erasure that removes the file
-- removes them too. "logos clear" removes a whole run.
CREATE TABLE analysis.logo_trial_pictures (
    run      text NOT NULL,
    media_id text NOT NULL REFERENCES analysis.media_jobs (media_id) ON DELETE CASCADE,
    -- Its number in the run, and why it was drawn: "any" (at random) or
    -- "page" (one of several of the same page).
    number   integer NOT NULL,
    part     text NOT NULL CHECK (part IN ('any', 'page')),
    -- waiting; done; gone (its file is deleted or can't be read); spare
    -- (enough of its kind were done).
    state    text NOT NULL DEFAULT 'waiting' CHECK (state IN ('waiting', 'done', 'gone', 'spare')),
    -- A video's frame, and its time.
    frame    integer NOT NULL DEFAULT 0,
    frame_ms bigint NOT NULL DEFAULT 0,
    width    integer NOT NULL DEFAULT 0,
    height   integer NOT NULL DEFAULT 0,
    finder   text NOT NULL DEFAULT '',
    embedder text NOT NULL DEFAULT '',
    find_ms  real NOT NULL DEFAULT 0,
    embed_ms real NOT NULL DEFAULT 0,
    -- A smaller copy, only of the pictures on the page a person looks at.
    picture  bytea,
    PRIMARY KEY (run, media_id),
    UNIQUE (run, number)
);
-- Deleting a job looks its pictures up by the ID alone.
CREATE INDEX logo_trial_pictures_media ON analysis.logo_trial_pictures (media_id);

CREATE TABLE analysis.logo_trial_places (
    run      text NOT NULL,
    media_id text NOT NULL,
    place    smallint NOT NULL,  -- 1 is the surest
    x        real NOT NULL,      -- left, top, width and height, in pixels
    y        real NOT NULL,
    w        real NOT NULL,
    h        real NOT NULL,
    score    real NOT NULL,
    vector   real[] NOT NULL,
    crop     bytea NOT NULL,
    PRIMARY KEY (run, media_id, place),
    FOREIGN KEY (run, media_id) REFERENCES analysis.logo_trial_pictures (run, media_id) ON DELETE CASCADE
);

-- +goose Down
DROP TABLE analysis.logo_trial_places;
DROP TABLE analysis.logo_trial_pictures;
