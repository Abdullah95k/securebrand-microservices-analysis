-- +goose Up
-- The group an action made (contracts v1.19.0, FaceActionOutcome.group_id):
-- a move without a target, or one face unlinked from a person's group. Kept
-- with the outcome, which is sent again unchanged; one decided before this
-- column stays without it.
ALTER TABLE analysis.face_action_outcomes ADD COLUMN group_id bigint;

-- +goose Down
ALTER TABLE analysis.face_action_outcomes DROP COLUMN group_id;
