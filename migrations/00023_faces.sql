-- +goose Up
-- Faces (REQ-028, the owner's D-095), part F2: the files whose faces were
-- looked for, and the media that carry them. The faces themselves are in
-- analysis.faces, whose vectors need pgvector: the media role makes it at
-- start when analysis.faces.enabled (as the embed role makes
-- analysis.embeddings), so a database without pgvector still migrates.
--
-- Faces belong to a file (its SHA-256): a file carried by several media
-- (a repost) is looked at once and linked to each.
CREATE TABLE analysis.face_files (
    sha256     text PRIMARY KEY,                -- the file's hex SHA-256
    status     text NOT NULL,                   -- checked | unreadable (the server can't read it)
    detector   text NOT NULL DEFAULT '',
    embedder   text NOT NULL DEFAULT '',
    width      integer NOT NULL DEFAULT 0,      -- as read (EXIF orientation applied): the boxes' frame
    height     integer NOT NULL DEFAULT 0,
    frames     integer NOT NULL DEFAULT 1,      -- pictures looked at (a video's frames)
    -- Faces found at the detector's min_score, and what became of them:
    -- kept, or counted as too small, turned too far, over max_faces or
    -- blurred.
    found      integer NOT NULL DEFAULT 0,
    kept       integer NOT NULL DEFAULT 0,
    small      integer NOT NULL DEFAULT 0,
    turned     integer NOT NULL DEFAULT 0,
    over_limit integer NOT NULL DEFAULT 0,
    blurred    integer NOT NULL DEFAULT 0,
    checked_at timestamptz NOT NULL DEFAULT now()
);

-- Each media (post image, comment image, cover...) that carries the file,
-- with what an erasure looks for: the source and the owning item.
CREATE TABLE analysis.face_media (
    sha256           text NOT NULL REFERENCES analysis.face_files ON DELETE CASCADE,
    media_id         text NOT NULL,
    platform         text NOT NULL,
    source_id        text,
    owner_content_id text,
    kind             text NOT NULL,
    linked_at        timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (sha256, media_id)
);
CREATE INDEX face_media_media_idx ON analysis.face_media (media_id);
CREATE INDEX face_media_source_idx ON analysis.face_media (source_id);
CREATE INDEX face_media_owner_idx ON analysis.face_media (owner_content_id);

-- Crops to delete from the faces bucket (an erasure in apply mode): the
-- erasure runs in a transaction, the bucket is not part of it, so the keys
-- wait here and the media role deletes them.
CREATE TABLE analysis.face_crop_deletes (
    crop_key  text PRIMARY KEY,
    queued_at timestamptz NOT NULL DEFAULT now(),
    tries     integer NOT NULL DEFAULT 0
);

-- +goose Down
DROP TABLE IF EXISTS analysis.faces; -- made by the media role (EnsureFaces)
DROP TABLE analysis.face_crop_deletes;
DROP TABLE analysis.face_media;
DROP TABLE analysis.face_files;
