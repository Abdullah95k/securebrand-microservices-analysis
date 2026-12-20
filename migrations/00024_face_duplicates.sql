-- +goose Up
-- Faces (REQ-028), part F2b: a video keeps only the best face of each
-- person it shows (analysis.faces.video_dedupe, the master's answer 4 of
-- 20 Dec); the other faces of the same person are counted here.
ALTER TABLE analysis.face_files
    ADD COLUMN duplicate integer NOT NULL DEFAULT 0; -- a video's faces of a person already kept, from a better frame

-- +goose Down
ALTER TABLE analysis.face_files DROP COLUMN IF EXISTS duplicate;
