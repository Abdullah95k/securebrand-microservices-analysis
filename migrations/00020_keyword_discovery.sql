-- +goose Up
-- REQ-027, a keyword list that grows (the owner's D-094, the master's
-- answers of 20 Dec 2026): once a day the hashtags and short phrases of
-- items matched to a keyword group are counted, and the terms that keep
-- coming back or are rising become candidates; newly approved entities
-- too. A model then checks each candidate (a later change), and accepted
-- terms go to the collectors on analysis.discovered_keywords.v1. The
-- owner's list and its variants never change here. Nothing is deleted:
-- counts, candidates and every decision are kept. These tables hold counts
-- and public terms, not items or authors.

-- The days counted: one row per Iraq-time day, written when the day is
-- counted (items: every visible item of the day, posts and comments,
-- including comments held unread under D-093; matched: those matched to a
-- keyword group).
CREATE TABLE analysis.keyword_discovery_days (
    day         date PRIMARY KEY,
    items       integer NOT NULL,
    matched     integer NOT NULL,
    groups      integer NOT NULL,
    terms       integer NOT NULL,           -- rows written to keyword_term_daily
    counted_at  timestamptz NOT NULL DEFAULT now(),
    seconds     real NOT NULL DEFAULT 0
);

-- Matched items per group and day (the lift's denominator).
CREATE TABLE analysis.keyword_group_daily (
    day    date NOT NULL,
    grp    text NOT NULL,
    items  integer NOT NULL,
    PRIMARY KEY (day, grp)
);

-- A term's counts in one group's matched items on one day. kind: hashtag
-- ("#" and the normalised tag), phrase (1 to 3 normalised words), entity
-- (an approved entity's name; entity_id set). authors and sources are
-- distinct per day, capped (8 and 4: enough for the thresholds), so a sum
-- over days can count one author twice. spelling: a form as written.
CREATE TABLE analysis.keyword_term_daily (
    day        date NOT NULL,
    grp        text NOT NULL,
    kind       text NOT NULL,
    term       text NOT NULL,
    items      integer NOT NULL,
    authors    smallint NOT NULL,
    sources    smallint NOT NULL,
    spelling   text NOT NULL,
    entity_id  text NOT NULL DEFAULT '',
    PRIMARY KEY (day, grp, kind, term)
);
CREATE INDEX keyword_term_daily_term_idx ON analysis.keyword_term_daily (grp, kind, term, day);

-- A term's items among all the day's items, only for terms of
-- keyword_term_daily that day and for discovered terms (accepted or
-- active), whose last match it gives.
CREATE TABLE analysis.term_background_daily (
    day    date NOT NULL,
    term   text NOT NULL,
    items  integer NOT NULL,
    PRIMARY KEY (day, term)
);

-- One row per discovered term, keyed by its group and normalised term.
-- state: candidate (found, not yet checked), accepted, active, rejected,
-- expired, blocked. keyword_id (contracts.KeywordID of group, language and
-- spelling) is set once a model gives its language. The evidence columns
-- are the latest candidate pass's 7-day counts.
CREATE TABLE analysis.discovered_keywords (
    grp              text NOT NULL,
    term             text NOT NULL,
    kind             text NOT NULL,                 -- hashtag | phrase | entity
    source           text NOT NULL,                 -- hashtag | phrase | rising | entity | pinned
    spelling         text NOT NULL,
    entity_id        text NOT NULL DEFAULT '',
    keyword_id       text UNIQUE,
    language         text,
    script           text,
    ambiguous        boolean NOT NULL DEFAULT false,
    state            text NOT NULL DEFAULT 'candidate',
    score            real,
    items            integer NOT NULL DEFAULT 0,
    authors          integer NOT NULL DEFAULT 0,
    sources          integer NOT NULL DEFAULT 0,
    trend            real NOT NULL DEFAULT 0,
    lift             real NOT NULL DEFAULT 0,
    evidence_day     date,
    first_seen_at    timestamptz NOT NULL DEFAULT now(),
    last_matched_at  timestamptz,
    expires_at       timestamptz,
    -- The model's latest decision (analysis.discovered_keyword_decisions),
    -- the evidence it saw, and when to ask again.
    decision_id      bigint,
    decided_at       timestamptz,
    asked_items      integer,
    next_ask_at      timestamptz,
    -- Published on analysis.discovered_keywords.v1: grows with each change.
    version          integer NOT NULL DEFAULT 0,
    published_version integer NOT NULL DEFAULT 0,
    updated_at       timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (grp, term)
);
CREATE INDEX discovered_keywords_state_idx ON analysis.discovered_keywords (state, grp);

-- Every model decision on a term, append-only.
CREATE TABLE analysis.discovered_keyword_decisions (
    decision_id     bigserial PRIMARY KEY,
    grp             text NOT NULL,
    term            text NOT NULL,
    decided_at      timestamptz NOT NULL DEFAULT now(),
    decision        text NOT NULL,                  -- accept | reject
    accepted        boolean NOT NULL,               -- decision accept, relevance high enough, no flag
    to_grp          text,                           -- the group the model put it in
    entity_id       text,
    relevance       real,
    generic         boolean NOT NULL DEFAULT false,
    spam            boolean NOT NULL DEFAULT false,
    unsafe          boolean NOT NULL DEFAULT false,
    ambiguous       boolean NOT NULL DEFAULT false,
    language        text,
    script          text,
    reason          text,
    items           integer NOT NULL,
    authors         integer NOT NULL,
    sources         integer NOT NULL,
    trend           real NOT NULL DEFAULT 0,
    model           text NOT NULL,
    prompt_version  text NOT NULL,
    request_id      uuid
);
CREATE INDEX discovered_keyword_decisions_term_idx ON analysis.discovered_keyword_decisions (grp, term, decided_at);

-- Pins and blocks by a person (the CLI now, the portal later): a pinned
-- term is always active, a blocked one never. grp '' applies to every
-- group. Lifting one sets lifted_at; the row stays.
CREATE TABLE analysis.keyword_overrides (
    override_id  bigserial PRIMARY KEY,
    grp          text NOT NULL DEFAULT '',
    term         text NOT NULL,
    spelling     text NOT NULL,
    action       text NOT NULL,                     -- pin | block
    by_whom      text NOT NULL,
    note         text,
    created_at   timestamptz NOT NULL DEFAULT now(),
    lifted_at    timestamptz,
    lifted_by    text
);
CREATE UNIQUE INDEX keyword_overrides_live_idx ON analysis.keyword_overrides (grp, term) WHERE lifted_at IS NULL;

-- Held comments are counted by day.
CREATE INDEX comment_holds_created_idx ON analysis.comment_holds (created_at);

-- +goose Down
DROP INDEX analysis.comment_holds_created_idx;
DROP TABLE analysis.keyword_overrides;
DROP TABLE analysis.discovered_keyword_decisions;
DROP TABLE analysis.discovered_keywords;
DROP TABLE analysis.term_background_daily;
DROP TABLE analysis.keyword_term_daily;
DROP TABLE analysis.keyword_group_daily;
DROP TABLE analysis.keyword_discovery_days;
