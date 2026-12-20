-- +goose Up
-- The portal's face actions (portal.face_actions.v1, REQ-028 F5). A person
-- a DEFINE makes keeps the portal's own reference for it (person_ref, a
-- UUID the portal made): one person per reference. Applied actions are
-- kept in analysis.face_actions under the portal's action ID, as the
-- CLI's are; refused ones here, with a reason category (never the
-- engine's message, which may name a person or an account), so that
-- reading the topic again refuses them again without trying.
ALTER TABLE analysis.persons ADD COLUMN person_ref uuid;
CREATE UNIQUE INDEX persons_person_ref ON analysis.persons (person_ref) WHERE person_ref IS NOT NULL;

CREATE TABLE analysis.face_action_refusals (
    action_id       text PRIMARY KEY,           -- the portal's UUID
    action          text NOT NULL,              -- link | define | merge_groups | merge_persons | move | not_a_face | unlink | accept | reject | undo
    occurred_at     timestamptz NOT NULL,
    actor_user_id   text NOT NULL,              -- the portal's opaque user ID
    actor_role      text NOT NULL,              -- staff_admin | staff_team | org_admin | org_member
    actor_entity_id text NOT NULL,
    reason          text NOT NULL,              -- refused (by the rules) | invalid_id | not_built
    refused_at      timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE IF EXISTS analysis.face_action_refusals;
DROP INDEX IF EXISTS analysis.persons_person_ref;
ALTER TABLE analysis.persons DROP COLUMN IF EXISTS person_ref;
