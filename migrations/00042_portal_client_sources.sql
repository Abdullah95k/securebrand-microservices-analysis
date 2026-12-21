-- +goose Up
-- Each portal organisation's sources (portal.client_sources.v1, contracts
-- v1.13.0, owner D-102): every page an organisation lists, its own (own)
-- and those it watches (watched). Account IDs and roles only: no names,
-- list kinds or links. Every record is stored; it counts (copied into
-- client_sources) only while analysis.client_sources.apply is on.

-- The organisation and the record whose set is held. client_id is the
-- portal's organisation UUID. event_id is empty until a record passes the
-- contract; rejected_event_id is the latest record passed over, when newer.
-- left_out counts erased accounts left out of the held set. ack_version
-- numbers the acknowledgements on analysis.client_sources_applied.v1.
CREATE TABLE analysis.portal_clients (
    client_id          text PRIMARY KEY,
    event_id           text NOT NULL DEFAULT '',
    sent_at            timestamptz,
    closed             boolean NOT NULL DEFAULT false,
    rejected_event_id  text NOT NULL DEFAULT '',
    left_out           integer NOT NULL DEFAULT 0,
    ack_version        integer NOT NULL DEFAULT 0,
    updated_at         timestamptz NOT NULL DEFAULT now()
);

-- The pages of each organisation's set, in the contract's form
-- ("<platform>:account:<id>"). A page dropped from a set keeps its row,
-- marked removed, and stops counting (keep all data); listed again, it
-- counts again. An erased account's row takes its replacement ID and is
-- marked removed (or goes, where the set holds the replacement already);
-- an erased account is never stored under its own ID.
CREATE TABLE analysis.portal_sources (
    client_id   text NOT NULL REFERENCES analysis.portal_clients (client_id),
    account_id  text NOT NULL,
    role        text NOT NULL CHECK (role IN ('own', 'watched')),
    added_at    timestamptz NOT NULL DEFAULT now(),
    removed_at  timestamptz,
    PRIMARY KEY (client_id, account_id)
);
CREATE INDEX portal_sources_account_idx ON analysis.portal_sources (account_id);

-- Whether the sets were last applied, to notice the switch turning (one
-- row, written when the consumer starts).
CREATE TABLE analysis.portal_sources_state (
    id        boolean PRIMARY KEY DEFAULT true CHECK (id),
    applying  boolean NOT NULL
);

-- The client_sources rows copied from a portal set ('portal'); NULL for the
-- rows our team keeps. Turning applying off removes the portal's rows only.
ALTER TABLE analysis.client_sources ADD COLUMN managed_by text;

-- +goose Down
DELETE FROM analysis.client_sources WHERE managed_by = 'portal';
ALTER TABLE analysis.client_sources DROP COLUMN managed_by;
DROP TABLE analysis.portal_sources_state;
DROP TABLE analysis.portal_sources;
DROP TABLE analysis.portal_clients;
