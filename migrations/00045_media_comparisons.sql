-- +goose Up
-- A second model's reading of a sample of images, beside the answer that
-- counts (owner D-108: our own models are compared with today's model, not
-- with people). A test's table: nothing publishes it, and no account ID is
-- in it. A row goes with its analysis, so an erasure that removes a picture's
-- analysis removes this too.
CREATE TABLE analysis.media_comparisons (
    media_id         text NOT NULL REFERENCES analysis.media_analyses (media_id) ON DELETE CASCADE,
    model            text NOT NULL,
    provider         text NOT NULL,
    compared_at      timestamptz NOT NULL DEFAULT now(),
    platform         text NOT NULL,
    kind             text NOT NULL,
    -- ok; invalid (not the JSON asked for); cut_short (max_tokens); refused;
    -- timeout (analysis.media.compare.timeout).
    outcome          text NOT NULL CHECK (outcome IN ('ok', 'invalid', 'cut_short', 'refused', 'timeout')),
    latency_ms       bigint NOT NULL,
    prompt_version   text NOT NULL,
    taxonomy_version text NOT NULL,
    -- The answer that counted when both models saw the picture, kept here
    -- because a later analysis replaces it in media_analyses.
    reference_model  text NOT NULL,
    reference        jsonb NOT NULL,
    result           jsonb,
    PRIMARY KEY (media_id, model)
);

-- +goose Down
DROP TABLE analysis.media_comparisons;
