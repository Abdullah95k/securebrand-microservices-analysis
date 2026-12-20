-- +goose Up
-- Keyword variants (the owner, 20 Dec 2026): the owner's keyword list (the
-- Secret keyword-list, never in git) is copied here, and the keywords job
-- asks a model for the other ways people write each keyword: Iraqi
-- dialect, Arabizi, nicknames, misspellings, Kurdish, hashtags. Collectors
-- get them on analysis.keyword_variants.v1. Nothing is deleted: a keyword
-- that leaves the list is marked unlisted, and a variant a later run no
-- longer gives keeps its row with its last version.
CREATE TABLE analysis.keywords (
    keyword_id      text PRIMARY KEY,         -- contracts.KeywordID(grp, language, keyword)
    keyword         text NOT NULL,
    grp             text NOT NULL,
    language        text NOT NULL,
    listed          boolean NOT NULL DEFAULT true,
    first_listed_at timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    -- The last run: its input's SHA-256 (keyword, group, language and
    -- prompt version; the same input is never sent twice), the version it
    -- made (grows with every run), its model and prompt version.
    input_hash      bytea,
    version         integer NOT NULL DEFAULT 0,
    model           text,
    prompt_version  text,
    expanded_at     timestamptz,
    -- A run in progress, and failed runs (tried again later).
    lease_until     timestamptz,
    tries           integer NOT NULL DEFAULT 0,
    next_try_at     timestamptz
);

CREATE TABLE analysis.keyword_variants (
    keyword_id    text NOT NULL REFERENCES analysis.keywords (keyword_id),
    variant_id    text NOT NULL,              -- contracts.KeywordID(grp, language, spelling)
    spelling      text NOT NULL,
    language      text NOT NULL,
    script        text NOT NULL,              -- arabic or latin
    kind          text NOT NULL,              -- dialect, arabizi, nickname, misspelling, kurdish, hashtag, other
    confidence    real NOT NULL,
    ambiguous     boolean NOT NULL DEFAULT false,
    -- The keyword's versions that gave it: current while last_version is
    -- the keyword's version.
    first_version integer NOT NULL,
    last_version  integer NOT NULL,
    PRIMARY KEY (keyword_id, variant_id)
);
CREATE INDEX keyword_variants_variant_idx ON analysis.keyword_variants (variant_id);

-- +goose Down
DROP TABLE analysis.keyword_variants;
DROP TABLE analysis.keywords;
