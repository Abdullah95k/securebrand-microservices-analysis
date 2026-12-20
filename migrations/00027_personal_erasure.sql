-- +goose Up
-- Erasure of personal data (lifecycle.erasure.v1, contracts v1.8.0, the
-- owner's D-098): an account's profile, pictures, faces and flags go; its
-- posts, comments and media stay under a replacement ID.
--
-- analysis.erasures keeps these requests too (subject "account" or
-- "person"). subject_key holds the subject's ID only while the request
-- waits (record mode); once applied it is cleared, and only the keyed hash
-- stays.
ALTER TABLE analysis.erasures
    ADD COLUMN event_id       text,
    ADD COLUMN platform       text,
    ADD COLUMN replacement_id text,
    ADD COLUMN order_ref      text,
    ADD COLUMN subject_hash   bytea;
CREATE INDEX erasures_pending ON analysis.erasures (received_at)
    WHERE done_at IS NULL AND subject IN ('account', 'person');

-- An erased account, by the keyed hash of its ID (HMAC-SHA256 with
-- analysis.erasure.hash_key), and the ID that takes its place. Content it
-- publishes later is stored under replacement_id; nothing describing it is
-- stored again.
CREATE TABLE analysis.erasure_suppressions (
    subject_hash   bytea PRIMARY KEY,
    replacement_id text NOT NULL,
    request_id     text NOT NULL,
    created_at     timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE IF EXISTS analysis.erasure_suppressions;
DROP INDEX IF EXISTS analysis.erasures_pending;
ALTER TABLE analysis.erasures
    DROP COLUMN IF EXISTS event_id,
    DROP COLUMN IF EXISTS platform,
    DROP COLUMN IF EXISTS replacement_id,
    DROP COLUMN IF EXISTS order_ref,
    DROP COLUMN IF EXISTS subject_hash;
