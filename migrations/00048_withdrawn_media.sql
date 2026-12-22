-- +goose Up
-- Media files a collector withdrew: a record without a value on
-- content.media.v1, which tks sends for the cover of a sound whose maker
-- asked to have their data erased (D-098). Nobody told us that maker, so
-- the erasure itself can't find the cover. In apply mode the cover goes, and
-- its ID stays here so that the same file announced later isn't analysed
-- again; in record mode it only waits. The collector's own random-looking
-- file IDs: no account's ID is in it, nor which request it was for.
CREATE TABLE analysis.withdrawn_media (
    media_id     text PRIMARY KEY,
    withdrawn_at timestamptz NOT NULL DEFAULT now(),
    -- When apply mode dealt with it; until then it waits.
    applied_at   timestamptz
);
CREATE INDEX withdrawn_media_waiting ON analysis.withdrawn_media (withdrawn_at) WHERE applied_at IS NULL;

-- +goose Down
DROP TABLE analysis.withdrawn_media;
