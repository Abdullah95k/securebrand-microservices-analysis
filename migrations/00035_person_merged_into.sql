-- +goose Up
-- The portal's MERGE_PERSONS (REQ-028 F5 part 2): a person merged into
-- another is withdrawn and points to them (published as
-- Person.merged_into, contracts v1.11.0); undo clears both. Erasing the
-- person it points to clears the pointer.
ALTER TABLE analysis.persons ADD COLUMN merged_into bigint REFERENCES analysis.persons ON DELETE SET NULL;

-- +goose Down
ALTER TABLE analysis.persons DROP COLUMN IF EXISTS merged_into;
