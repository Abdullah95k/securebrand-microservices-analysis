-- +goose Up
-- Other models beside today's, on the same texts ("sb-analysis models"; the
-- owner's decision of 29 December 2026). A test's tables: only that command
-- reads them, and nothing publishes them. They hold no text.
CREATE TABLE analysis.model_trial_texts (
    run        text NOT NULL,
    content_id text NOT NULL,
    created_at timestamptz NOT NULL, -- finds its row in content_items
    -- The text's number on the reader's page, drawn at random.
    place      integer NOT NULL,
    route      text NOT NULL,
    -- Texts with the same number go to a model in one request.
    request    integer NOT NULL,
    PRIMARY KEY (run, content_id),
    UNIQUE (run, place)
);
-- An erasure looks texts up by their ID alone.
CREATE INDEX model_trial_texts_content ON analysis.model_trial_texts (content_id);

CREATE TABLE analysis.model_trial_requests (
    run             text NOT NULL,
    -- "today", or another model as asked for (pipeline.ModelWay).
    way             text NOT NULL,
    pass            smallint NOT NULL, -- today's model reads twice
    request         integer NOT NULL,
    model           text NOT NULL,
    -- ok; invalid (not the JSON asked for, or empty); cut_short (at the
    -- answer's limit); refused; rejected (the server won't take such a
    -- request); error (no answer: asked again when the run goes on).
    outcome         text NOT NULL CHECK (outcome IN ('ok', 'invalid', 'cut_short', 'refused', 'rejected', 'error')),
    error           text NOT NULL DEFAULT '',
    texts           integer NOT NULL,
    answered        integer NOT NULL,
    invalid_topics  integer NOT NULL,
    input_tokens    integer NOT NULL, -- without the cached ones
    cached_tokens   integer NOT NULL,
    output_tokens   integer NOT NULL,
    thinking_tokens integer NOT NULL, -- part of output_tokens
    latency_ms      bigint NOT NULL,
    cost_usd        double precision NOT NULL,
    asked_at        timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (run, way, pass, request)
);

CREATE TABLE analysis.model_trial_readings (
    run        text NOT NULL,
    way        text NOT NULL,
    pass       smallint NOT NULL,
    content_id text NOT NULL,
    result     jsonb NOT NULL,
    PRIMARY KEY (run, way, pass, content_id),
    FOREIGN KEY (run, content_id) REFERENCES analysis.model_trial_texts (run, content_id) ON DELETE CASCADE
);

-- +goose Down
DROP TABLE analysis.model_trial_readings;
DROP TABLE analysis.model_trial_requests;
DROP TABLE analysis.model_trial_texts;
