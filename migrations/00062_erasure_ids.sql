-- +goose Up
-- On Facebook the ID of most commenters is a code that is another one a day
-- later (25 Dec 2026), so somebody who asks for their data to be deleted has
-- many. The other IDs of the person an erasure is about wait here until they
-- are erased as well, then their rows go: only the keyed hash of each stays
-- (analysis.erasure_suppressions). They come with the request, from our own
-- accounts with the request's handle, and from content that comes back under
-- the replacement ID.
CREATE TABLE analysis.erasure_ids (
    request_id     text NOT NULL,   -- '' until the request with this replacement is read
    account_id     text NOT NULL,
    replacement_id text NOT NULL,
    added_at       timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (request_id, account_id)
);

-- The hash of the person's handle (contracts v1.18.0), kept like subject_key:
-- only until the request is applied.
ALTER TABLE analysis.erasures ADD COLUMN subject_handle_sha256 text;

-- +goose Down
ALTER TABLE analysis.erasures DROP COLUMN subject_handle_sha256;
DROP TABLE analysis.erasure_ids;
