-- +goose Up
-- REQ-027, the owner's D-095 (20 Dec 2026): a term qualifies once it has
-- been in 5 matched items in all, over every day counted, with no window.
-- A running total per group and term, added to as each day is counted
-- (every term of the day's matched items with at least one item, the most
-- frequent first, up to analysis.keywords.discover.max_daily_totals).
-- Counts and public terms only, no item text; nothing is deleted.
CREATE TABLE analysis.keyword_term_totals (
    grp          text NOT NULL,
    kind         text NOT NULL,                 -- hashtag | phrase | entity
    term         text NOT NULL,
    items        integer NOT NULL,
    -- Sums of the daily distinct counts (capped at 8 and 4 a day).
    authors      integer NOT NULL,
    sources      integer NOT NULL,
    days         integer NOT NULL,
    last_items   integer NOT NULL,              -- items on last_day
    -- On the days the term was seen in the group: the group's matched
    -- items, the term's items among all items, and all items (its lift).
    group_items  bigint NOT NULL DEFAULT 0,
    background   bigint NOT NULL DEFAULT 0,
    all_items    bigint NOT NULL DEFAULT 0,
    spelling     text NOT NULL,                 -- a form as written, the first seen
    entity_id    text NOT NULL DEFAULT '',
    first_day    date NOT NULL,
    last_day     date NOT NULL,
    PRIMARY KEY (grp, kind, term)
);
CREATE INDEX keyword_term_totals_last_idx ON analysis.keyword_term_totals (last_day);

-- From the days already counted (their terms with at least
-- min_daily_items items a day; terms seen once a day before this change
-- were not kept).
INSERT INTO analysis.keyword_term_totals (grp, kind, term, items, authors, sources, days, last_items, group_items, background,
    all_items, spelling, entity_id, first_day, last_day)
SELECT t.grp, t.kind, t.term, sum(t.items), sum(t.authors), sum(t.sources), count(*), (array_agg(t.items ORDER BY t.day DESC))[1],
    coalesce(sum(g.items), 0), coalesce(sum(b.items), 0), sum(d.items),
    (array_agg(t.spelling ORDER BY t.day, t.spelling))[1], max(t.entity_id), min(t.day), max(t.day)
FROM analysis.keyword_term_daily t
JOIN analysis.keyword_discovery_days d ON d.day = t.day
LEFT JOIN analysis.keyword_group_daily g ON g.day = t.day AND g.grp = t.grp
LEFT JOIN analysis.term_background_daily b ON b.day = t.day AND b.term = t.term
GROUP BY t.grp, t.kind, t.term;

-- +goose Down
DROP TABLE analysis.keyword_term_totals;
