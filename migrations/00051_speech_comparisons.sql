-- +goose Up
-- A second speech model hears some of the videos today's has transcribed
-- (analysis.media.video.compare, the master, 22 December 2026), so that a
-- person can compare both texts before the owner switches. A test's tables:
-- nothing publishes them. A row goes with its video's analysis, so an
-- erasure that removes the one removes the other, and no account is in it.
CREATE TABLE analysis.speech_comparisons (
    media_id        text NOT NULL REFERENCES analysis.media_analyses (media_id) ON DELETE CASCADE,
    model           text NOT NULL,
    compared_at     timestamptz NOT NULL DEFAULT now(),
    -- ok; failed (the server answered with an error); timeout.
    outcome         text NOT NULL CHECK (outcome IN ('ok', 'failed', 'timeout')),
    -- The pair's number on the reader's page (ok only), never given twice.
    place           integer,
    -- Which text the page calls A: the second model's, or today's.
    second_first    boolean NOT NULL,
    seconds         real NOT NULL,
    loud_background boolean NOT NULL,
    -- Today's text, kept here because a later analysis replaces it in
    -- media_analyses, and how long it took.
    reference_model text NOT NULL,
    reference       text NOT NULL,
    reference_ms    bigint NOT NULL,
    transcript      text,
    latency_ms      bigint NOT NULL,
    pieces          jsonb,
    PRIMARY KEY (media_id, model),
    UNIQUE (model, place),
    CHECK ((outcome = 'ok') = (place IS NOT NULL AND transcript IS NOT NULL))
);

-- One row a model under test: since when, until when at the latest, how many
-- videos are wanted, the last number given, and until when a worker holds
-- the model (one video at a time, over all workers).
CREATE TABLE analysis.speech_comparison_runs (
    model      text PRIMARY KEY,
    started_at timestamptz NOT NULL DEFAULT now(),
    stop_at    timestamptz NOT NULL,
    videos     integer NOT NULL,
    last_place integer NOT NULL DEFAULT 0,
    busy_until timestamptz NOT NULL
);

-- +goose Down
DROP TABLE analysis.speech_comparison_runs;
DROP TABLE analysis.speech_comparisons;
