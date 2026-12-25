-- +goose Up
-- What became of each portal keyword action (portal.keyword_actions.v1),
-- answered on analysis.keyword_action_outcomes.v1 (contracts v1.17.0) when
-- analysis.keywords.discover.actions.outcomes is on. One outcome per action:
-- its first is kept here and sent again unchanged whenever the action is
-- read again. An action kept in analysis.keyword_actions before this was on
-- gets its outcome from there, once. A record that fails the contract is
-- kept only here.
CREATE TABLE analysis.keyword_action_outcomes (
    action_id   text PRIMARY KEY,           -- the portal's UUID
    result      text NOT NULL CHECK (result IN ('applied', 'unchanged', 'refused')),
    reason      text NOT NULL DEFAULT '' CHECK (reason IN ('', 'not_allowed', 'listed', 'not_found', 'blocked', 'unknown_group', 'invalid', 'superseded')),
    keyword_id  text NOT NULL DEFAULT '',   -- the term; it holds the spelling: never logged
    decided_at  timestamptz NOT NULL,
    CHECK ((result = 'refused') = (reason <> ''))
);

-- +goose Down
DROP TABLE analysis.keyword_action_outcomes;
