-- +goose NO TRANSACTION
-- +goose Up
-- Old posts' pictures through the provider's batch API, at half the price
-- (analysis.media.batch, off by default; 26 Dec 2026, with the platform). A
-- file in a batch stays pending and leased for the batch's lifetime:
--   batch_request  the request that carries it (provider_requests);
--   batch_context  what its result needs from when it was prepared: the
--                  prompt's versions and the QR codes read from the picture;
--   batch_off      its batch gave no usable answer: it goes alone from then
--                  on, in real time.
-- The first two are cleared with its result, or when its batch gives none.
-- The batches themselves are rows of provider_batches with the status
-- 'media_open' while they run: the text lanes' polls take 'in_progress' ones
-- only, in this version and in those before it.
-- The index finds a file whose twin (the same SHA-256) is in a batch now.
-- Defaults, so adding the columns rewrites nothing. Additions only.
ALTER TABLE analysis.media_jobs ADD COLUMN IF NOT EXISTS batch_request uuid;
ALTER TABLE analysis.media_jobs ADD COLUMN IF NOT EXISTS batch_context jsonb;
ALTER TABLE analysis.media_jobs ADD COLUMN IF NOT EXISTS batch_off boolean NOT NULL DEFAULT false;
DROP INDEX CONCURRENTLY IF EXISTS analysis.media_jobs_in_batch_idx;
CREATE INDEX CONCURRENTLY media_jobs_in_batch_idx ON analysis.media_jobs (sha256) WHERE batch_request IS NOT NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS analysis.media_jobs_in_batch_idx;
ALTER TABLE analysis.media_jobs DROP COLUMN IF EXISTS batch_off;
ALTER TABLE analysis.media_jobs DROP COLUMN IF EXISTS batch_context;
ALTER TABLE analysis.media_jobs DROP COLUMN IF EXISTS batch_request;
