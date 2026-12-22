-- +goose Up
-- Reading the comments that hold a name the portal's organisations follow
-- (portal.tracked_names.v1, owner D-112), and the guard that keeps a new
-- name out while it looks like an everyday word. Additions only.

-- state: new (not enough comments counted yet to judge it), trial (read;
-- not yet 7 whole days counted), over (held back: more than 1% of all
-- comments before it passed), passed (read, and never held back by itself),
-- released or held (a person's choice, analysis.tracked_names.release and
-- .hold_back). passed_at: when it passed. checked: how many stored comments
-- checked_named was counted over. searched_at: when the comments held
-- unread had been searched for it (NULL: still to do); searching: in the
-- search under way. loud_at: read, and since when in more than 1% of a
-- day's comments.
ALTER TABLE analysis.tracked_names ADD COLUMN state text NOT NULL DEFAULT 'new'
    CHECK (state IN ('new', 'trial', 'over', 'passed', 'released', 'held'));
ALTER TABLE analysis.tracked_names ADD COLUMN state_at timestamptz NOT NULL DEFAULT now();
ALTER TABLE analysis.tracked_names ADD COLUMN passed_at timestamptz;
ALTER TABLE analysis.tracked_names ADD COLUMN checked bigint NOT NULL DEFAULT 0;
ALTER TABLE analysis.tracked_names ADD COLUMN searched_at timestamptz;
ALTER TABLE analysis.tracked_names ADD COLUMN searching boolean NOT NULL DEFAULT false;
ALTER TABLE analysis.tracked_names ADD COLUMN loud_at timestamptz;
UPDATE analysis.tracked_names n SET checked = s.checked FROM analysis.tracked_name_set s
WHERE n.text IS NOT NULL AND s.checked_event_id = s.event_id;

-- states_at: when a name's state last changed, so every ingest pod loads
-- them again. search_at, search_id: how far back the search of the held
-- comments has come (NULL: none under way).
ALTER TABLE analysis.tracked_name_set ADD COLUMN states_at timestamptz NOT NULL DEFAULT now();
ALTER TABLE analysis.tracked_name_set ADD COLUMN search_at timestamptz;
ALTER TABLE analysis.tracked_name_set ADD COLUMN search_id text NOT NULL DEFAULT '';
-- checked_held: how many of the stored comments it was counted over were
-- held unread, for what the held ones would cost to read.
ALTER TABLE analysis.tracked_name_set ADD COLUMN checked_held bigint NOT NULL DEFAULT 0;

-- Which row each place of a record's list was, so a person's choice, made
-- by event_id and place, still finds its name when a newer list has come.
-- Numbers only, no name.
CREATE TABLE analysis.tracked_name_lists (
    event_id  text PRIMARY KEY,
    stored_at timestamptz NOT NULL DEFAULT now(),
    name_ids  bigint[] NOT NULL
);
INSERT INTO analysis.tracked_name_lists (event_id, name_ids)
SELECT s.event_id, coalesce((SELECT array_agg(n.id ORDER BY n.place) FROM analysis.tracked_names n WHERE n.text IS NOT NULL), '{}')
FROM analysis.tracked_name_set s WHERE s.event_id <> '';

-- Comments read only because they hold a name: as they came (read_new), or
-- later from those held (read_held); and by name, both.
ALTER TABLE analysis.tracked_name_totals ADD COLUMN read_new bigint NOT NULL DEFAULT 0;
ALTER TABLE analysis.tracked_name_totals ADD COLUMN read_held bigint NOT NULL DEFAULT 0;
ALTER TABLE analysis.tracked_name_daily ADD COLUMN read bigint NOT NULL DEFAULT 0;

-- Held comments (analysis.comment_holds) that hold a name being read: a
-- work list, emptied as they are read. The comments themselves stay.
CREATE TABLE analysis.tracked_name_waiting (
    content_id text NOT NULL,
    name_id    bigint NOT NULL REFERENCES analysis.tracked_names (id),
    created_at timestamptz NOT NULL,
    PRIMARY KEY (content_id, name_id)
);
CREATE INDEX tracked_name_waiting_created_idx ON analysis.tracked_name_waiting (created_at DESC, content_id);

-- +goose Down
DROP TABLE analysis.tracked_name_waiting;
ALTER TABLE analysis.tracked_name_daily DROP COLUMN read;
ALTER TABLE analysis.tracked_name_totals DROP COLUMN read_held;
ALTER TABLE analysis.tracked_name_totals DROP COLUMN read_new;
DROP TABLE analysis.tracked_name_lists;
ALTER TABLE analysis.tracked_name_set DROP COLUMN checked_held;
ALTER TABLE analysis.tracked_name_set DROP COLUMN search_id;
ALTER TABLE analysis.tracked_name_set DROP COLUMN search_at;
ALTER TABLE analysis.tracked_name_set DROP COLUMN states_at;
ALTER TABLE analysis.tracked_names DROP COLUMN loud_at;
ALTER TABLE analysis.tracked_names DROP COLUMN searching;
ALTER TABLE analysis.tracked_names DROP COLUMN searched_at;
ALTER TABLE analysis.tracked_names DROP COLUMN checked;
ALTER TABLE analysis.tracked_names DROP COLUMN passed_at;
ALTER TABLE analysis.tracked_names DROP COLUMN state_at;
ALTER TABLE analysis.tracked_names DROP COLUMN state;
