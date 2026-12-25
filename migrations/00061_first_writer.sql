-- +goose Up
-- An item keeps its first writer, in author_id and author_key alike (25 Dec
-- 2026). Before, a comment read again with another text took the writer's
-- newest ID in author_id only. On Facebook most commenters' IDs are codes
-- that change within a day, so the two parted, and an erasure, which finds
-- items by author_key, missed them. The first writer comes back.

-- What the columns held before is kept (the owner's "keep all data"), so
-- that this can be undone. An erasure deletes a person's rows here too.
CREATE TABLE analysis.replaced_writers (
    created_at timestamptz NOT NULL,
    content_id text NOT NULL,
    author_id  text NOT NULL,
    author_key bytea,
    PRIMARY KEY (created_at, content_id)
);
INSERT INTO analysis.replaced_writers (created_at, content_id, author_id, author_key)
SELECT created_at, content_id, author_id, author_key FROM analysis.content_items
WHERE author_id IS NOT NULL AND author_key IS DISTINCT FROM convert_to(author_id, 'UTF8');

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
UPDATE analysis.content_items c SET author_id = r.author_id, author_key = r.author_key
FROM analysis.replaced_writers r WHERE c.created_at = r.created_at AND c.content_id = r.content_id;
DROP TABLE analysis.replaced_writers;
