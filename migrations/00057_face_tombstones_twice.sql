-- +goose Up
-- Kafka's compaction never touches the newest file of a partition, and a
-- new one starts only when a later record is written. On a quiet topic
-- (analysis.persons.v1) the record before a tombstone, with a name in it,
-- would stay readable until something else is published. So a tombstone
-- goes out twice, the second once the first one's file is due to be
-- closed (segment.ms, an hour). again_at is when the second is due; NULL:
-- none is.
ALTER TABLE analysis.face_published ADD COLUMN again_at timestamptz;
CREATE INDEX face_published_again ON analysis.face_published (again_at) WHERE again_at IS NOT NULL;

-- +goose Down
DROP INDEX IF EXISTS analysis.face_published_again;
ALTER TABLE analysis.face_published DROP COLUMN IF EXISTS again_at;
