-- +goose Up
-- Faces (REQ-028), part F3b: the actions a person takes on faces, groups,
-- proposals and known people (design note sections 5 and 14). Every one is
-- kept, with who took it; nothing is deleted, except by "erase a person".
CREATE TABLE analysis.face_actions (
    action_id    text PRIMARY KEY,            -- given by the CLI or the portal: the same action again changes nothing
    kind         text NOT NULL,               -- person_add, link, define, merge, move, not_face, unlink, accept, reject, seed, erase_person, undo
    actor_id     text NOT NULL,               -- who: a user id, or the name given to the CLI
    actor_role   text NOT NULL,               -- admin | team (ours: everything) | entity (an entity's user: its media only)
    actor_entity text,                        -- the entity of an entity's user
    targets      jsonb NOT NULL DEFAULT '{}', -- group, into, face, person, proposal, account, undo; a new person's name
    note         text NOT NULL DEFAULT '',
    changes      jsonb,                       -- the decisions it changed, before and after, for undo; NULL: it can't be undone
    undoes       text REFERENCES analysis.face_actions,
    undone_by    text REFERENCES analysis.face_actions,
    created_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX face_actions_created ON analysis.face_actions (created_at);

-- A person created by mistake is withdrawn, not deleted (undo of person_add
-- or define): no longer offered, its row kept.
ALTER TABLE analysis.persons ADD COLUMN withdrawn_at timestamptz;

-- +goose Down
ALTER TABLE analysis.persons DROP COLUMN IF EXISTS withdrawn_at;
DROP TABLE IF EXISTS analysis.face_actions;
