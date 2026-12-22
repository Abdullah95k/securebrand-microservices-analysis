-- +goose Up
-- The covers of TikTok sounds stored so far name the wrong account: tks put
-- the author of the post there, not the sound's maker (MediaReady.account_id
-- is the owner item's account, so the maker's). Erasing somebody who only
-- used a song would then delete another person's cover. We can't tell which
-- are right, so the account is emptied; the picture's job, analysis, faces
-- and links stay as they are.
--
-- Order: this has to run before the first record from a tks with the fix
-- (it leaves account_id empty unless the sound is the author's own), because
-- it would empty those right accounts too. On a new, empty database it does
-- nothing; a whole old database restored brings its own migration history,
-- so it runs there.
UPDATE analysis.media_jobs SET source_id = NULL
WHERE kind = 'image' AND owner_content_id LIKE 'tt:audio:%' AND source_id IS NOT NULL;
UPDATE analysis.media_analyses SET source_id = NULL
WHERE kind = 'image' AND owner_content_id LIKE 'tt:audio:%' AND source_id IS NOT NULL;
UPDATE analysis.face_media SET source_id = NULL
WHERE kind = 'image' AND owner_content_id LIKE 'tt:audio:%' AND source_id IS NOT NULL;

-- +goose Down
-- The emptied accounts were wrong and aren't kept: nothing to put back.
SELECT 1;
