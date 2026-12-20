-- +goose Up
-- The portal's keyword actions (portal.keyword_actions.v1, contracts
-- v1.10.0): every one is kept, with who took it and what it did, refused
-- ones too; the same action again changes nothing. The pins and blocks it
-- sets are in analysis.keyword_overrides (set_by_action, lifted_by_action);
-- a removal is a person's reject in analysis.discovered_keyword_decisions
-- (model 'person', request_id the action ID).
CREATE TABLE analysis.keyword_actions (
    action_id       text PRIMARY KEY,           -- the portal's UUID
    action          text NOT NULL,              -- add | pin | unpin | block | unblock | remove
    occurred_at     timestamptz NOT NULL,
    actor_user_id   text NOT NULL,              -- the portal's opaque user ID
    actor_role      text NOT NULL,              -- staff_admin | staff_team | org_admin | org_member
    actor_entity_id text NOT NULL,
    surface         text NOT NULL DEFAULT '',
    client_build    text NOT NULL DEFAULT '',
    -- As sent.
    keyword_id      text NOT NULL DEFAULT '',
    spelling        text NOT NULL DEFAULT '',
    grp             text NOT NULL DEFAULT '',
    language        text NOT NULL DEFAULT '',
    entity_id       text NOT NULL DEFAULT '',
    reason          text NOT NULL DEFAULT '',
    -- The term it acted on (its group, '' for every group, and key); NULL
    -- when refused before one was found.
    target_grp      text,
    target_term     text,
    -- applied | unchanged | stale | refused_<why>
    outcome         text NOT NULL,
    applied_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX keyword_actions_target_idx ON analysis.keyword_actions (target_grp, target_term, occurred_at)
    WHERE target_term IS NOT NULL;

-- +goose Down
DROP TABLE IF EXISTS analysis.keyword_actions;
