-- +goose Up
-- Everyday words among the search terms (REQ-027, D-094; the platform, 2
-- January 2027): a word of ordinary news Arabic looks special to a keyword
-- group, because nearly all our items are Iraqi. So each discovered term and
-- each variant is also compared between the posts of accounts tied to Iraq
-- and those of accounts from abroad. Counts only: no account and no post.
--
-- home_posts and away_posts: the posts read on each side that hold the term
-- (away_posts without those that also name one of the owner's own keywords);
-- away_accounts: from how many accounts abroad; times: how many times as
-- frequent at accounts tied to Iraq; compared_at: when (NULL: never).
-- everyday: the rule's answer, kept beside the model's own (ambiguous), so a
-- recheck by the model doesn't undo it. everyday_out: what the collectors were
-- last told because of it. Adding columns with a constant default rewrites
-- nothing.
ALTER TABLE analysis.discovered_keywords
    ADD COLUMN home_posts integer, ADD COLUMN away_posts integer, ADD COLUMN away_accounts integer,
    ADD COLUMN times real, ADD COLUMN compared_at timestamptz,
    ADD COLUMN everyday boolean NOT NULL DEFAULT false, ADD COLUMN everyday_out boolean NOT NULL DEFAULT false;
ALTER TABLE analysis.keyword_variants
    ADD COLUMN home_posts integer, ADD COLUMN away_posts integer, ADD COLUMN away_accounts integer,
    ADD COLUMN times real, ADD COLUMN compared_at timestamptz,
    ADD COLUMN everyday boolean NOT NULL DEFAULT false, ADD COLUMN everyday_out boolean NOT NULL DEFAULT false;

-- One row per day whose count was followed by a comparison.
CREATE TABLE analysis.keyword_comparisons (
    day            date PRIMARY KEY,
    home_accounts  integer NOT NULL,
    away_accounts  integer NOT NULL,
    home_posts     integer NOT NULL,           -- posts read
    away_posts     integer NOT NULL,
    terms          integer NOT NULL,           -- discovered terms compared
    everyday_terms integer NOT NULL,
    variants       integer NOT NULL,
    everyday_variants integer NOT NULL,
    compared_at    timestamptz NOT NULL DEFAULT now(),
    seconds        real NOT NULL
);

-- +goose Down
DROP TABLE analysis.keyword_comparisons;
ALTER TABLE analysis.keyword_variants
    DROP COLUMN home_posts, DROP COLUMN away_posts, DROP COLUMN away_accounts, DROP COLUMN times, DROP COLUMN compared_at,
    DROP COLUMN everyday, DROP COLUMN everyday_out;
ALTER TABLE analysis.discovered_keywords
    DROP COLUMN home_posts, DROP COLUMN away_posts, DROP COLUMN away_accounts, DROP COLUMN times, DROP COLUMN compared_at,
    DROP COLUMN everyday, DROP COLUMN everyday_out;
