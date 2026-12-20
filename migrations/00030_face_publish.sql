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

-- A proposal waits off the topic until every face it names is in a media
-- item announced through the contract (the master, 20 Dec): a new media
-- item of a file queues the open proposals about its faces.
CREATE INDEX face_proposals_open_face ON analysis.face_proposals (face_id) WHERE state = 'open';
CREATE INDEX face_proposals_open_group ON analysis.face_proposals (group_id) WHERE state = 'open';
CREATE INDEX face_proposals_open_other ON analysis.face_proposals (other_group_id) WHERE state = 'open';

-- +goose Down
-- The triggers EnsureFaces made go with their functions.
DROP FUNCTION IF EXISTS analysis.face_publish_persons() CASCADE;
DROP FUNCTION IF EXISTS analysis.face_publish_face_proposals() CASCADE;
DROP FUNCTION IF EXISTS analysis.face_publish_face_groups() CASCADE;
DROP FUNCTION IF EXISTS analysis.face_publish_faces() CASCADE;
DROP FUNCTION IF EXISTS analysis.face_publish_face_media() CASCADE;
DROP INDEX IF EXISTS analysis.face_proposals_open_other;
DROP INDEX IF EXISTS analysis.face_proposals_open_group;
DROP INDEX IF EXISTS analysis.face_proposals_open_face;
ALTER TABLE analysis.face_proposals DROP COLUMN IF EXISTS account_id,
    DROP COLUMN IF EXISTS link_entity;
ALTER TABLE analysis.persons DROP COLUMN IF EXISTS defined_entity;
DROP TABLE IF EXISTS analysis.face_published;
DROP TABLE IF EXISTS analysis.face_publish_queue;
