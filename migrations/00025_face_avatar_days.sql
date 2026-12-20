-- +goose Up
-- Faces (REQ-028), part F2c: commenters' profile pictures (the owner's
-- D-097) sent to the face server per day (the store's day, Iraq time),
-- all media pods together, for analysis.faces.avatar_daily_cap. One small
-- row a day.
CREATE TABLE analysis.face_avatar_days (
    day     date PRIMARY KEY,
    checked integer NOT NULL DEFAULT 0
);

-- +goose Down
DROP TABLE IF EXISTS analysis.face_avatar_days;
