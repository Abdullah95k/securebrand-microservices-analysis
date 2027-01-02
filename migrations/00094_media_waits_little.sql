-- +goose Up
-- Posts to be read once more for their pictures and videos: those with little
-- text of their own first, as the files say most of what they say. More come a
-- day than analysis.media_context.again_daily allows (2 January 2027). An
-- addition only; an older version leaves it false.
ALTER TABLE analysis.media_waits ADD COLUMN IF NOT EXISTS little boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE analysis.media_waits DROP COLUMN IF EXISTS little;
