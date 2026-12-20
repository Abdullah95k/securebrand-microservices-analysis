-- +goose Up
-- Faces (REQ-028), F4 part 2: analysis.media_faces.v1. The media role
-- makes, at start with the face tables (EnsureFaces), a trigger on
-- analysis.media_jobs that queues a media item for the publish job when
-- its job comes for a file already checked, when its details change (an
-- erasure's replacement account or owner) or when it goes (an erased
-- account's pictures), and the column analysis.faces.frame (a video
-- face's frame among the frames checked). Nothing to change here; going
-- down removes that trigger with its function.
SELECT 1;

-- +goose Down
DROP FUNCTION IF EXISTS analysis.face_publish_media_jobs() CASCADE;
