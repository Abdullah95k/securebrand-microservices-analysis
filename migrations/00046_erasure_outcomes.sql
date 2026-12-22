-- +goose Up
-- Our answer to each personal-data erasure (lifecycle.erasure_outcomes.v1,
-- contracts v1.15.0): the portal shows our staff from it that a person's data
-- is gone. It is sent only in apply mode, and only once everything is
-- finished: this schema, the face crops, and what was published again.
ALTER TABLE analysis.erasures
    -- When its data was erased, by this database's clock (the transaction's).
    ADD COLUMN applied_at  timestamptz,
    -- Whether any pass found something about the subject: "done", not
    -- "nothing held". A later pass that finds nothing doesn't change it.
    ADD COLUMN found       boolean NOT NULL DEFAULT false,
    -- Why the request can't be applied; it isn't tried again. The subject's
    -- ID isn't kept with it.
    ADD COLUMN refusal     text CHECK (refusal IN ('invalid', 'replacement_taken')),
    -- The newest outbox record when all else was finished: the answer waits
    -- until every record up to it has gone out.
    ADD COLUMN outbox_mark bigint,
    -- The last answer queued to be sent, when, and how many so far (the event
    -- ID's number).
    ADD COLUMN answer      text,
    ADD COLUMN answered_at timestamptz,
    ADD COLUMN answers     integer NOT NULL DEFAULT 0;
UPDATE analysis.erasures SET applied_at = done_at,
    found = EXISTS (SELECT 1 FROM jsonb_each_text(coalesce(stats, '{}'::jsonb)) AS s(name, n) WHERE s.n ~ '^[1-9]')
WHERE done_at IS NOT NULL AND subject IN ('account', 'person');
CREATE INDEX erasures_unanswered ON analysis.erasures (received_at)
    WHERE answered_at IS NULL AND subject IN ('account', 'person') AND (done_at IS NOT NULL OR refusal IS NOT NULL);

-- What other jobs still have to finish for an applied erasure, one row each;
-- the job that finishes it deletes the row. No subject's ID is in it.
--   day:      a day's rollups, to be worked out again (ref: the date)
--   face:     a face record that went out and changed (ref: <topic>:<key>)
--   location: the account's location that went out, to be withdrawn (ref: the
--             hex keyed hash of the account's ID)
CREATE TABLE analysis.erasure_waits (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    request_id text NOT NULL,
    kind       text NOT NULL CHECK (kind IN ('day', 'face', 'location')),
    ref        text NOT NULL,
    since      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX erasure_waits_request ON analysis.erasure_waits (request_id);
CREATE INDEX erasure_waits_ref ON analysis.erasure_waits (kind, ref);

-- +goose Down
DROP TABLE analysis.erasure_waits;
DROP INDEX analysis.erasures_unanswered;
ALTER TABLE analysis.erasures
    DROP COLUMN applied_at,
    DROP COLUMN found,
    DROP COLUMN refusal,
    DROP COLUMN outbox_mark,
    DROP COLUMN answer,
    DROP COLUMN answered_at,
    DROP COLUMN answers;
