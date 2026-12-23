-- +goose Up
-- Old items get a priority of their own, 3, behind everything else
-- (analysis.history): what was published more than 3 days before it came
-- here. New entries take it at ingest; this gives it to the ones already
-- waiting, which came with the first reads of accounts since collection
-- started on 23 December. Entries in a batch or held by a claim are left as
-- they are (SKIP LOCKED: ingest and the claims go on meanwhile).
WITH old AS (
    SELECT content_id, route FROM analysis.analysis_queue
    WHERE lane = 'batch' AND priority IN (1, 2) AND request_id IS NULL AND reason IN ('new', 'edit')
      AND (lease_until IS NULL OR lease_until < now())
      AND created_at < enqueued_at - interval '3 days'
    FOR UPDATE SKIP LOCKED)
UPDATE analysis.analysis_queue q SET priority = 3
FROM old WHERE q.content_id = old.content_id AND q.route = old.route;

-- +goose Down
UPDATE analysis.analysis_queue SET priority = 2 WHERE priority = 3;
