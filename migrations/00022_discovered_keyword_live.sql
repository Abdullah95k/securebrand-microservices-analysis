-- +goose Up
-- REQ-027 PR 3: active discovered terms go out on
-- analysis.discovered_keywords.v1 (contracts v1.7.0), compacted, keyed by
-- keyword_id. live: the topic holds a record for the term (the last one
-- published was a record, not a tombstone), so a term that stops being
-- active gets a tombstone only when it has one to withdraw.
ALTER TABLE analysis.discovered_keywords ADD COLUMN live boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE analysis.discovered_keywords DROP COLUMN live;
