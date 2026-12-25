-- +goose Up
-- What became of the result of a file fbs announced on its own topic
-- (fb.media.ready.v1) when it was looked at for analysis.media.v1
-- (analysis.media.facebook_results): 'sent', or why it was left out. NULL:
-- not looked at yet; also every file announced through the contract, whose
-- result always goes out. It makes sending the stored ones safe to run again.
ALTER TABLE analysis.media_analyses ADD COLUMN fb_result text;

-- Those not looked at yet (fbs's own IDs are bare UUIDs, the contract's hold
-- a colon).
CREATE INDEX media_analyses_fb_waiting_idx ON analysis.media_analyses (analyzed_at)
    WHERE fb_result IS NULL AND media_id NOT LIKE '%:%';

-- The same for a file's faces on analysis.media_faces.v1: 'sent', or why the
-- file was left out. NULL: not looked at yet, or from the contract.
ALTER TABLE analysis.face_media ADD COLUMN fb_result text;
CREATE INDEX face_media_fb_waiting_idx ON analysis.face_media (linked_at)
    WHERE fb_result IS NULL AND media_id NOT LIKE '%:%';

-- +goose Down
DROP INDEX analysis.face_media_fb_waiting_idx;
ALTER TABLE analysis.face_media DROP COLUMN fb_result;
DROP INDEX analysis.media_analyses_fb_waiting_idx;
ALTER TABLE analysis.media_analyses DROP COLUMN fb_result;
