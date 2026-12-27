-- +goose NO TRANSACTION
-- +goose Up
-- Embeddings for posts only (analysis.embed.skip_comments): the comments
-- waiting in the queue stay in it, so the posts among them need an order of
-- their own. Additions only.
-- Built concurrently: results are written to the queue all the time. A
-- concurrent build that fails leaves an invalid index behind: dropping any
-- first lets a retry build it again.
DROP INDEX CONCURRENTLY IF EXISTS analysis.embed_queue_new_posts_idx;
CREATE INDEX CONCURRENTLY embed_queue_new_posts_idx ON analysis.embed_queue (enqueued_at) WHERE NOT old AND content_id NOT LIKE '%:comment:%';
DROP INDEX CONCURRENTLY IF EXISTS analysis.embed_queue_old_posts_idx;
CREATE INDEX CONCURRENTLY embed_queue_old_posts_idx ON analysis.embed_queue (created_at DESC) WHERE old AND content_id NOT LIKE '%:comment:%';

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS analysis.embed_queue_old_posts_idx;
DROP INDEX CONCURRENTLY IF EXISTS analysis.embed_queue_new_posts_idx;
