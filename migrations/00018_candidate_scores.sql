-- +goose Up
-- Candidate scores (the owner, 20 Dec 2026; contracts v1.3.0 and v1.4.0):
-- every account a discovery source finds (discovery.candidate.v1) gets a
-- relevance score on analysis.candidate_score.v1, and collectors check the
-- best ones first. Nothing is dropped for a low score (owner D-092).
-- Score v1 costs nothing: keyword hits, Iraq signals, tracked entities,
-- evidence weight and the account's analysed posts. Additions only.

-- The account's bio (content.account.v1), for the score; the latest
-- observation counts (envelope.version).
ALTER TABLE analysis.accounts ADD COLUMN bio text;
ALTER TABLE analysis.accounts ADD COLUMN bio_language text;
ALTER TABLE analysis.accounts ADD COLUMN profile_version bigint;
-- A candidate known only by its handle finds its account by it. The table
-- is new (00014) and small while collection is paused.
CREATE INDEX accounts_handle_idx ON analysis.accounts (platform, lower(handle)) WHERE handle IS NOT NULL;

-- Discovery candidates: the latest record per Kafka key (target platform
-- and account reference), as received. A new record, or a new bio for its
-- account, marks it to score again; it is also scored again every
-- analysis.candidates.rescore_every (posts, keywords and entities change).
CREATE TABLE analysis.candidates (
    candidate_key   text PRIMARY KEY,     -- the record's Kafka key, used again for its score
    target_platform text NOT NULL,        -- the contract's code: fb, ig, tt, yt
    account_id      text,                 -- account.id, when the record has it
    handle          text,
    event_id        text NOT NULL,        -- the latest discovery.candidate.v1 event
    found_at        timestamptz,
    record          bytea NOT NULL,       -- that event (protobuf)
    received_at     timestamptz NOT NULL DEFAULT now(),
    -- The account found for it in analysis.accounts (by ID, else by
    -- handle on its platform) when it was last scored.
    resolved_account_id text,
    dirty           boolean NOT NULL DEFAULT true,
    checked_at      timestamptz,          -- last scored, published or not
    -- The last published score: its version and its hash (what the score
    -- read and found); the same hash is never published twice.
    version         integer NOT NULL DEFAULT 0,
    score_hash      bytea
);
CREATE INDEX candidates_todo_idx ON analysis.candidates (checked_at NULLS FIRST) WHERE dirty;
CREATE INDEX candidates_checked_idx ON analysis.candidates (checked_at);
CREATE INDEX candidates_account_idx ON analysis.candidates (account_id) WHERE account_id IS NOT NULL;
CREATE INDEX candidates_resolved_idx ON analysis.candidates (resolved_account_id) WHERE resolved_account_id IS NOT NULL;

-- Every published score, newest version last (provenance.analysis_version).
CREATE TABLE analysis.candidate_scores (
    candidate_key      text NOT NULL REFERENCES analysis.candidates (candidate_key) ON DELETE CASCADE,
    version            integer NOT NULL,
    event_id           text NOT NULL,
    candidate_event_id text NOT NULL,
    account_id         text,
    score              real NOT NULL,
    band               text NOT NULL,     -- high, medium, low
    matched_keyword_ids text[],
    matched_rules      text[],
    matched_entity_ids text[],
    topics             text[],
    topic_matches      jsonb,
    inputs             text[] NOT NULL,   -- name, bio, evidence, posts
    score_hash         bytea NOT NULL,
    scored_at          timestamptz NOT NULL,
    PRIMARY KEY (candidate_key, version)
);
CREATE INDEX candidate_scores_account_idx ON analysis.candidate_scores (account_id) WHERE account_id IS NOT NULL;

-- +goose Down
DROP TABLE analysis.candidate_scores;
DROP TABLE analysis.candidates;
DROP INDEX analysis.accounts_handle_idx;
ALTER TABLE analysis.accounts DROP COLUMN profile_version;
ALTER TABLE analysis.accounts DROP COLUMN bio_language;
ALTER TABLE analysis.accounts DROP COLUMN bio;
