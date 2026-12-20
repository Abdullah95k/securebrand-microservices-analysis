-- +goose Up
-- Keyword discovery (REQ-027), contracts v1.10.0: the pins and blocks go
-- out on analysis.keyword_overrides.v1 (compacted, kwo:<n>), each at its
-- next version when set and once more when lifted. Kept with each: the
-- language it was set in (those set before this take their term's), and
-- the portal.keyword_actions.v1 actions that set and lifted it (empty from
-- the CLI). Every override is published once from version 1.
ALTER TABLE analysis.keyword_overrides
    ADD COLUMN language text,
    ADD COLUMN set_by_action text,
    ADD COLUMN lifted_by_action text,
    ADD COLUMN version integer NOT NULL DEFAULT 1,
    ADD COLUMN published_version integer NOT NULL DEFAULT 0;
UPDATE analysis.keyword_overrides SET version = 2 WHERE lifted_at IS NOT NULL;
CREATE INDEX keyword_overrides_unpublished_idx ON analysis.keyword_overrides (override_id) WHERE version > published_version;

-- +goose Down
DROP INDEX analysis.keyword_overrides_unpublished_idx;
ALTER TABLE analysis.keyword_overrides
    DROP COLUMN published_version,
    DROP COLUMN version,
    DROP COLUMN lifted_by_action,
    DROP COLUMN set_by_action,
    DROP COLUMN language;
