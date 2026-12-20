-- +goose Up
-- The entity kind of the item each media belongs to (MediaReady.owner_kind:
-- post, comment, account, audio, playlist), carried from the announcement
-- through the media queue to face_media. An organisation's user acts on a
-- face only when one of its media is a post's or a comment's, of one of the
-- organisation's sources: a source's own profile picture or banner, a
-- sound's cover or a playlist's stays with our team (the master, 21 Dec).
ALTER TABLE analysis.media_jobs ADD COLUMN owner_kind text;
ALTER TABLE analysis.face_media ADD COLUMN owner_kind text;

-- Media stored before: the kind is the owner ID's middle part
-- (platform:kind:id). An owner ID that doesn't read so leaves it empty,
-- which counts as our team's only.
UPDATE analysis.face_media SET owner_kind = split_part(owner_content_id, ':', 2)
WHERE owner_kind IS NULL AND owner_content_id ~ '^[^:]+:[^:]+:.+$';

-- +goose Down
ALTER TABLE analysis.face_media DROP COLUMN owner_kind;
ALTER TABLE analysis.media_jobs DROP COLUMN owner_kind;
