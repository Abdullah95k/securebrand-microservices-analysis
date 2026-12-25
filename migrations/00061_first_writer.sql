-- +goose Up
-- An item keeps its first writer, in author_id and author_key alike (25 Dec
-- 2026). Before, a comment read again with another text took the writer's
-- newest ID in author_id only. On Facebook most commenters' IDs are codes
-- that change within a day, so the two parted, and an erasure, which finds
-- items by author_key, missed them. The first writer comes back.
UPDATE analysis.content_items SET author_id = convert_from(author_key, 'UTF8')
WHERE author_id IS NOT NULL AND author_key IS NOT NULL AND author_key <> convert_to(author_id, 'UTF8')
  AND position(convert_to(':account:', 'UTF8') IN author_key) > 0;

-- An item first read without its writer has no key, and one first read from
-- fbs's own topics has fbs's hash of the writer; once the writer is named,
-- that is its key.
UPDATE analysis.content_items SET author_key = convert_to(author_id, 'UTF8')
WHERE author_id IS NOT NULL AND (author_key IS NULL
  OR author_key <> convert_to(author_id, 'UTF8') AND position(convert_to(':account:', 'UTF8') IN author_key) = 0);

-- +goose Down
-- Nothing to take back: the columns hold what they are meant to hold.
SELECT 1;
