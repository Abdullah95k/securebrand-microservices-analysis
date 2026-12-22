-- +goose Up
-- The names the portal's organisations follow (portal.tracked_names.v1,
-- contracts v1.16.0, owner D-112): one list, the brands and competitors of
-- all of them. A comment holding one is to be read. These tables count what
-- that would add; nothing is read by them yet.

-- The set held (one row): the record it came with, how many names it has,
-- how many the one before had and how many of those are gone; and the count
-- over the latest comments stored when it arrived (checked: comments looked
-- through, of them holding a name, of those held unread).
CREATE TABLE analysis.tracked_name_set (
    id               boolean PRIMARY KEY DEFAULT true CHECK (id),
    event_id         text NOT NULL DEFAULT '',
    sent_at          timestamptz,
    names            integer NOT NULL DEFAULT 0,
    names_before     integer NOT NULL DEFAULT 0,
    names_lost       integer NOT NULL DEFAULT 0,
    stored_at        timestamptz,
    checked_event_id text NOT NULL DEFAULT '',
    checked_at       timestamptz,
    checked          bigint NOT NULL DEFAULT 0,
    checked_named    bigint NOT NULL DEFAULT 0,
    checked_extra    bigint NOT NULL DEFAULT 0
);

-- The names. place is a name's place in the record's list, from 0. A name
-- that leaves the set loses its text at once and keeps its row and counts
-- (the contract: a replaced set is kept nowhere, since all names together
-- show who the clients are). Listed again, it is a new row.
CREATE TABLE analysis.tracked_names (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    text          text,
    place         integer,
    added_at      timestamptz NOT NULL DEFAULT now(),
    removed_at    timestamptz,
    checked_named bigint NOT NULL DEFAULT 0,
    checked_extra bigint NOT NULL DEFAULT 0,
    CHECK ((text IS NULL) = (removed_at IS NOT NULL) AND (text IS NULL) = (place IS NULL))
);
CREATE UNIQUE INDEX tracked_names_text_idx ON analysis.tracked_names (text) WHERE text IS NOT NULL;

-- Per Iraq day, comments seen for the first time: looked through, holding a
-- name, and of those the extra ones, held unread for want of another reason
-- to read them. By name, and for the whole set (a comment holding two names
-- counts once).
CREATE TABLE analysis.tracked_name_totals (
    day      date PRIMARY KEY,
    comments bigint NOT NULL DEFAULT 0,
    named    bigint NOT NULL DEFAULT 0,
    extra    bigint NOT NULL DEFAULT 0
);
CREATE TABLE analysis.tracked_name_daily (
    day     date NOT NULL,
    name_id bigint NOT NULL REFERENCES analysis.tracked_names (id),
    named   bigint NOT NULL DEFAULT 0,
    extra   bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (day, name_id)
);

-- +goose Down
DROP TABLE analysis.tracked_name_daily;
DROP TABLE analysis.tracked_name_totals;
DROP TABLE analysis.tracked_names;
DROP TABLE analysis.tracked_name_set;
