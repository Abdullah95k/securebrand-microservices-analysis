-- +goose Up
-- Where accounts are from (owner D-101, docs/master/location-plan.md), L1b:
-- the stated signals and analysis.account_location.v1 (contracts v1.12.0,
-- compacted). Every account with a known location gets its own record (the
-- owner, 21 Dec: "every record", D-101 point 8).
--
-- location_inputs: for each account, its stated observations (kind,
-- country, governorate, city, flag-like; never the text they came from):
-- from its own record (content.account.v1), and from its display name as
-- content records carry it (every commenter and poster, at ingest, before
-- the comment sample). A change queues the account for the decision job
-- (decide_after). own_record: the account has a record of its own (one
-- that states nothing included), which the publish setting `public` keeps
-- to.
CREATE TABLE analysis.location_inputs (
    account_id     text PRIMARY KEY,
    platform       text NOT NULL,
    record         jsonb,                     -- observations from its own record
    record_version bigint,                    -- envelope.version: the highest wins
    name           jsonb,                     -- observations from its display name
    own_record     boolean NOT NULL DEFAULT false,
    updated_at     timestamptz NOT NULL DEFAULT now(),
    decide_after   timestamptz                -- NULL: decided as it stands
);
CREATE INDEX location_inputs_decide ON analysis.location_inputs (decide_after) WHERE decide_after IS NOT NULL;

-- account_locations: the decision for each account with a stated location,
-- kept as UNKNOWN when one it had is lost. signals: [{kind, country,
-- subdivision, count, weight}].
CREATE TABLE analysis.account_locations (
    account_id  text PRIMARY KEY,
    platform    text NOT NULL,
    basis       smallint NOT NULL,            -- analysis.v1.LocationBasis
    country     text,
    subdivision text,
    city        text,
    confidence  real NOT NULL,
    signals     jsonb NOT NULL,
    computed_at timestamptz NOT NULL
);

-- The publish job's queue, and what each account last went out as (its
-- version, and a hash of the record without its event ID, computed_at and
-- provenance), as for the faces. hash NULL: withdrawn (a tombstone went
-- out); the version stays, so an event ID ("<account>:<version>") is never
-- used twice. An erased account's row is deleted.
CREATE TABLE analysis.location_publish_queue (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    account_id text NOT NULL,
    queued_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE analysis.location_published (
    account_id   text PRIMARY KEY,
    version      integer NOT NULL,
    hash         bytea,
    published_at timestamptz NOT NULL DEFAULT now()
);

-- A published record carries the account's handle and name (owner D-092):
-- when they change, or first arrive, the account is queued so its record
-- goes out again, whatever wrote them (ingest, or the candidates'
-- profiles).
-- +goose StatementBegin
CREATE FUNCTION analysis.location_account_names() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'UPDATE' THEN
    IF NEW.handle IS NOT DISTINCT FROM OLD.handle AND NEW.display_name IS NOT DISTINCT FROM OLD.display_name THEN
      RETURN NULL;
    END IF;
  END IF;
  INSERT INTO analysis.location_publish_queue (account_id)
  SELECT NEW.account_id WHERE EXISTS (SELECT 1 FROM analysis.location_published p
                                      WHERE p.account_id = NEW.account_id AND p.hash IS NOT NULL);
  RETURN NULL;
END $$;
-- +goose StatementEnd
CREATE TRIGGER location_account_names AFTER INSERT OR UPDATE OF handle, display_name ON analysis.accounts
    FOR EACH ROW EXECUTE FUNCTION analysis.location_account_names();

-- +goose Down
DROP TRIGGER IF EXISTS location_account_names ON analysis.accounts;
DROP FUNCTION IF EXISTS analysis.location_account_names();
DROP TABLE IF EXISTS analysis.location_published;
DROP TABLE IF EXISTS analysis.location_publish_queue;
DROP TABLE IF EXISTS analysis.account_locations;
DROP TABLE IF EXISTS analysis.location_inputs;
