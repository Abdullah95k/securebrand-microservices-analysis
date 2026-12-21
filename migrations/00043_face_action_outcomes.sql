-- +goose Up
-- What sb-analysis did with each portal face action (portal.face_actions.v1),
-- answered on analysis.face_action_outcomes.v1 (contracts v1.13.0, owner
-- D-102): applied, or refused with a class. One outcome per action: its
-- first is kept here and sent again unchanged whenever the action is read
-- again. The class only, never the engine's message (it may name a person
-- or an account). An action decided before this table is given its outcome
-- the first time it is read again, from analysis.face_actions or
-- analysis.face_action_refusals.
CREATE TABLE analysis.face_action_outcomes (
    action_id   text PRIMARY KEY,   -- the portal's UUID
    event_id    text NOT NULL,      -- "<action_id>:outcome"
    result      text NOT NULL CHECK (result IN ('applied', 'refused')),
    reason      text NOT NULL DEFAULT '' CHECK (reason IN ('', 'out_of_scope', 'not_found', 'proposal_not_open', 'not_allowed', 'invalid', 'conflict')),
    decided_at  timestamptz NOT NULL DEFAULT now(),
    CHECK ((result = 'refused') = (reason <> ''))
);

-- +goose Down
DROP TABLE analysis.face_action_outcomes;
