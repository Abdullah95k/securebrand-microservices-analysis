-- +goose Up
-- Embeddings (D-086, the owner, 20 Dec 2026): an analysed post or comment
-- is queued here, and the embed role turns its text into a vector with a
-- local model. The vectors' table, its index and its agent view need the
-- pgvector extension, so the embed role makes them at start (and
-- `sb-analysis embeddings setup` does); this migration doesn't, so a
-- database without pgvector still migrates. Each row is one item to embed,
-- or to embed again after an edit.
CREATE TABLE analysis.embed_queue (
    content_id  text PRIMARY KEY,
    created_at  timestamptz NOT NULL,     -- the item's, for its row in content_items
    enqueued_at timestamptz NOT NULL DEFAULT now(),
    lease_until timestamptz,
    tries       integer NOT NULL DEFAULT 0
);
CREATE INDEX embed_queue_due_idx ON analysis.embed_queue (enqueued_at);

-- +goose Down
DROP TABLE analysis.embed_queue;
