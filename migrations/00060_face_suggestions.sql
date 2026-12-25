-- +goose Up
-- Naming or confirming a person looks for them among the unknown groups
-- held already: a reference face is compared once for the person it stands
-- for, and this keeps which were. (Until now only groups that changed
-- after the naming were looked at.)
CREATE TABLE analysis.face_compared (
    face_id     bigint PRIMARY KEY,
    person_id   bigint NOT NULL,
    compared_at timestamptz NOT NULL DEFAULT now()
);

-- A match or a merge our team rejected isn't proposed again.
CREATE INDEX face_proposals_rejected ON analysis.face_proposals (group_id, person_id, other_group_id) WHERE state = 'rejected';
-- The open matches of a person whose naming is undone.
CREATE INDEX face_proposals_open_person ON analysis.face_proposals (person_id) WHERE state = 'open' AND person_id IS NOT NULL;

-- +goose Down
DROP INDEX IF EXISTS analysis.face_proposals_open_person;
DROP INDEX IF EXISTS analysis.face_proposals_rejected;
DROP TABLE IF EXISTS analysis.face_compared;
