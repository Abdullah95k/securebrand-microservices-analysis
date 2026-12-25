-- +goose Up
-- The brands the portal follows (portal.tracked_brands.v1, contracts
-- v1.17.0) and the entity each is, answered on
-- analysis.tracked_brand_entities.v1. All brands together show who the
-- clients are: the list is written to no log line, metric or agent view. A
-- brand leaves with its tombstone, and so do the spellings known only from
-- here (entity_aliases.source = 'portal').
CREATE TABLE analysis.tracked_brands (
    brand_ref  text PRIMARY KEY,
    event_id   text NOT NULL,              -- the record held, which the answer names
    sent_at    timestamptz,                -- NULL: no record passed the contract yet
    type       text NOT NULL DEFAULT '',
    name       text NOT NULL DEFAULT '',
    name_en    text NOT NULL DEFAULT '',
    spellings  text[] NOT NULL DEFAULT '{}',
    state      text NOT NULL,              -- linked | under_review | refused
    reason     text NOT NULL DEFAULT '',   -- invalid | not_a_brand
    entity_id  text REFERENCES analysis.entities (entity_id),
    decided_by text NOT NULL DEFAULT 'code', -- code | team
    decided_at timestamptz NOT NULL DEFAULT now(),
    CHECK ((state = 'linked') = (entity_id IS NOT NULL)),
    CHECK ((state = 'refused') = (reason <> ''))
);
CREATE INDEX tracked_brands_entity_idx ON analysis.tracked_brands (entity_id);

-- An entity made from a brand of the portal: while no reading names it, it
-- is shown to no model, and goes when the last brand that is it goes.
ALTER TABLE analysis.entities ADD COLUMN from_portal boolean NOT NULL DEFAULT false;

-- +goose Down
DELETE FROM analysis.entity_aliases WHERE source = 'portal';
ALTER TABLE analysis.entities DROP COLUMN from_portal;
DROP TABLE analysis.tracked_brands;
