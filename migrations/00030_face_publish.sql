-- +goose Up
-- Faces (REQ-028), part F4: publishing the known people, the unknown
-- groups and the proposals (contracts v1.9.0: analysis.persons.v1,
-- analysis.face_groups.v1, analysis.face_proposals.v1, all compacted).
--
-- Every change to those rows queues its key here, from triggers the media
-- role makes at start with the face tables (EnsureFaces), so the matcher,
-- the actions, the proposals job and erasures are all covered. The publish
-- job builds each queued key's record as it now stands and writes it to the
-- outbox when it differs from the last one sent. A key may be queued many
-- times; the job reads each once.
CREATE TABLE analysis.face_publish_queue (
    id        bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    topic     text NOT NULL,                  -- person | group | proposal
    key       text NOT NULL,                  -- the row's ID
    queued_at timestamptz NOT NULL DEFAULT now()
);

-- What each key last went out as: its version (grows by one with each
-- change) and a hash of the record without its event ID, version and
-- provenance, to skip a record that didn't change. hash NULL: a tombstone
-- went out last.
CREATE TABLE analysis.face_published (
    topic        text NOT NULL,
    key          text NOT NULL,
    version      integer NOT NULL,
    hash         bytea,
    published_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (topic, key)
);

-- The entity whose user defined a person (Person.defined_by_entity_id,
-- shown while none of the person's links is confirmed by our team); NULL
-- when our team did.
ALTER TABLE analysis.persons ADD COLUMN defined_entity text;

-- On a proposal: the entity whose user made the link it asks our team to
-- confirm (confirm_link), kept after the link is confirmed; and the account
-- whose profile pictures it would seed a person from (seed).
ALTER TABLE analysis.face_proposals ADD COLUMN link_entity text,
    ADD COLUMN account_id text;

-- +goose Down
-- The triggers EnsureFaces made go with their functions.
DROP FUNCTION IF EXISTS analysis.face_publish_persons() CASCADE;
DROP FUNCTION IF EXISTS analysis.face_publish_face_proposals() CASCADE;
DROP FUNCTION IF EXISTS analysis.face_publish_face_groups() CASCADE;
DROP FUNCTION IF EXISTS analysis.face_publish_faces() CASCADE;
ALTER TABLE analysis.face_proposals DROP COLUMN IF EXISTS account_id,
    DROP COLUMN IF EXISTS link_entity;
ALTER TABLE analysis.persons DROP COLUMN IF EXISTS defined_entity;
DROP TABLE IF EXISTS analysis.face_published;
DROP TABLE IF EXISTS analysis.face_publish_queue;
