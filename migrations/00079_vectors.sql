-- +goose Up
-- Vectors for every text (docs/design/text-vectors.md): how far the job is,
-- for each kind of text, model and length, and what it paid each day. The
-- vectors themselves are in ClickHouse. New texts: those written to ClickHouse
-- before new_from are looked at; new_to and new_after are the window under way.
-- Older ones: month by month from the newest, in each by platform and ID.
-- Addition only.
CREATE TABLE IF NOT EXISTS analysis.vector_sources (
    source     text NOT NULL,
    model      text NOT NULL,
    dims       integer NOT NULL,
    began_at   timestamptz NOT NULL DEFAULT now(),
    new_from   timestamptz NOT NULL,
    new_to     timestamptz,
    new_after  bytea NOT NULL DEFAULT '',
    month      date NOT NULL,
    platform   text NOT NULL DEFAULT '',
    after_id   text NOT NULL DEFAULT '',
    old_done_at timestamptz,
    PRIMARY KEY (source, model, dims)
);
CREATE TABLE IF NOT EXISTS analysis.vector_days (
    day       date NOT NULL,
    model     text NOT NULL,
    requests  bigint NOT NULL DEFAULT 0,
    texts     bigint NOT NULL DEFAULT 0,
    tokens    bigint NOT NULL DEFAULT 0,
    usd       double precision NOT NULL DEFAULT 0,
    PRIMARY KEY (day, model)
);

-- +goose Down
DROP TABLE IF EXISTS analysis.vector_days;
DROP TABLE IF EXISTS analysis.vector_sources;
