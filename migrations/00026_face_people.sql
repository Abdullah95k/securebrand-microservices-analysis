-- +goose Up
-- Faces (REQ-028), part F3: known people, and the proposals a person
-- decides (design note sections 4 and 14). The unknown groups, whose
-- centres are vectors, are made at start with analysis.faces (pgvector).
CREATE TABLE analysis.persons (
    person_id  bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name       text NOT NULL,
    entity_id  text,                          -- a tracked entity, if any
    account_id text,                          -- a monitored account it was seeded from
    created_by text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- A proposal waits for a person: two unknown groups alike (merge), or a
-- face or a group like a known person (possible_match). Nothing here is
-- done by itself.
CREATE TABLE analysis.face_proposals (
    proposal_id    bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    kind           text NOT NULL,             -- merge | possible_match
    group_id       bigint,                    -- merge: the lower-numbered group; possible_match: the group, for a whole group
    other_group_id bigint,                    -- merge: the other group
    face_id        bigint,                    -- possible_match: the face, for one face
    person_id      bigint REFERENCES analysis.persons ON DELETE CASCADE,
    score          real NOT NULL,             -- the similarity behind it
    state          text NOT NULL DEFAULT 'open', -- open | accepted | rejected | stale
    created_at     timestamptz NOT NULL DEFAULT now(),
    decided_at     timestamptz,
    decided_by     text
);
CREATE UNIQUE INDEX face_proposals_open ON analysis.face_proposals
    (kind, coalesce(group_id, 0), coalesce(other_group_id, 0), coalesce(face_id, 0), coalesce(person_id, 0))
    WHERE state = 'open';

-- +goose Down
-- The groups (made at start, with their links from analysis.faces) go
-- with F3's tables; CASCADE drops the foreign keys pointing at them.
DROP TABLE IF EXISTS analysis.face_proposals;
DROP TABLE IF EXISTS analysis.face_groups CASCADE;
DROP TABLE IF EXISTS analysis.persons CASCADE;
