-- +goose Up
-- The local dialect detector's models (owner D-101, L2;
-- docs/master/location-plan.md section 4): each trained by
-- "sb-analysis dialect train" from the AI's labels (the platform's
-- ClickHouse, analysis's own login), kept here and never deleted, so a
-- model in use can always be named and an older one taken back.
--
-- model: the classifier (internal/dialect Encode): n-gram hashes folded
-- into 2^bits buckets with each dialect's log probability; no text, word
-- or ID. trained and evaluation are counts only: texts per dialect, and
-- agreement with the AI's labels on texts held out (accuracy is measured
-- against the AI, not against people). window_*: the analyses read.
CREATE TABLE analysis.dialect_models (
    id           bigserial PRIMARY KEY,
    created_at   timestamptz NOT NULL DEFAULT now(),
    source       text NOT NULL,
    window_start timestamptz NOT NULL,
    window_end   timestamptz NOT NULL,
    kinds        text[] NOT NULL,
    classes      text[] NOT NULL,
    max_n        integer NOT NULL,
    min_df       integer NOT NULL,
    bits         integer NOT NULL,
    temperature  double precision NOT NULL,
    features     integer NOT NULL,
    trained      jsonb NOT NULL,
    evaluation   jsonb NOT NULL,
    rows_read    bigint NOT NULL,
    model        bytea NOT NULL
);

-- +goose Down
DROP TABLE IF EXISTS analysis.dialect_models;
