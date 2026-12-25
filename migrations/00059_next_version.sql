-- +goose Up
-- The version of a published record after v (0: its first): one more, and
-- at least the time in minutes since 1970 (about 30 million in 2026).
-- Consumers keep the highest version of a key. After a restore from a
-- backup a counter goes on from the number the backup had, or from 1, and
-- the next records would lose to those sent before the restore; from the
-- time they win. Readings of items and media started from the time already
-- (migration 00052) but then only counted on, so the few made between the
-- backup and the restore could still win.
-- Rows already stored keep their versions; the next change takes the new
-- rule.
CREATE FUNCTION analysis.next_version(v integer) RETURNS integer
    LANGUAGE sql STABLE PARALLEL SAFE
    RETURN greatest(v + 1, floor(extract(epoch FROM now()) / 60)::integer);

-- An override's number (kwo:<n>) is given again after a restore, so its
-- first version follows the rule too.
ALTER TABLE analysis.keyword_overrides ALTER COLUMN version SET DEFAULT analysis.next_version(0);

-- +goose Down
ALTER TABLE analysis.keyword_overrides ALTER COLUMN version SET DEFAULT 1;
DROP FUNCTION analysis.next_version(integer);
