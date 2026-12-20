-- +goose Up
-- Reading the loud comments (owner D-093, item 6; REQ-026). A comment is
-- read when it names a tracked brand (brand), when its post's account is
-- in the hot tier (hot), when it is among its post's top comments by likes
-- plus replies (top, analysis.comments.always_top), or when it falls in
-- the fixed sample (sample, analysis.comments.sample_share). Any other
-- comment is held: its text is kept, unread, so it can still be read if it
-- climbs into its post's top comments later. Nothing is deleted ("keep all
-- data"); an erasure in apply mode removes held comments as it removes
-- stored ones. Additions only.

-- Why an item was read: post, brand, hot, top or sample. NULL for items
-- stored before this change.
ALTER TABLE analysis.content_items ADD COLUMN read_reason text;

-- Held comments: received, in none of the groups read, kept unread with
-- the record as decoded (core.Item), the latest observation winning. A
-- held comment that climbs into its post's top comments is stored and
-- queued like any other (read_at then says when).
CREATE TABLE analysis.comment_holds (
    content_id  text PRIMARY KEY,
    created_at  timestamptz NOT NULL,
    platform    text NOT NULL,
    post_id     text NOT NULL,
    source_id   text NOT NULL,
    author_key  bytea,
    version     bigint NOT NULL DEFAULT 0,
    observed_at timestamptz NOT NULL,
    status      text NOT NULL DEFAULT 'visible', -- visible | deleted
    item        jsonb NOT NULL,
    held_at     timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    read_at     timestamptz
);
CREATE INDEX comment_holds_author_idx ON analysis.comment_holds (author_key) WHERE author_key IS NOT NULL;
CREATE INDEX comment_holds_source_idx ON analysis.comment_holds (source_id);

-- Every comment's latest counts, read or not, so a post's comments can be
-- ranked: score = likes (else the reactions' total) + replies, from the
-- comment record or content.metrics.v1, the latest observation winning.
-- No text and no author.
CREATE TABLE analysis.comment_ranks (
    content_id  text PRIMARY KEY,
    post_id     text NOT NULL,
    platform    text NOT NULL,
    score       bigint NOT NULL DEFAULT 0,
    counted_at  timestamptz NOT NULL,
    updated_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX comment_ranks_post_idx ON analysis.comment_ranks (post_id, score DESC, content_id);

-- Posts whose comments' counts changed, or that got a held comment, since
-- the ranking job last looked: a work list, emptied as it is read.
CREATE TABLE analysis.comment_rank_todo (
    post_id text PRIMARY KEY,
    since   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX comment_rank_todo_since_idx ON analysis.comment_rank_todo (since);

-- Per day and platform: comments read by reason, and held.
ALTER TABLE analysis.comment_sample_daily ADD COLUMN read_brand bigint NOT NULL DEFAULT 0;
ALTER TABLE analysis.comment_sample_daily ADD COLUMN read_hot bigint NOT NULL DEFAULT 0;
ALTER TABLE analysis.comment_sample_daily ADD COLUMN read_top bigint NOT NULL DEFAULT 0;
ALTER TABLE analysis.comment_sample_daily ADD COLUMN read_sample bigint NOT NULL DEFAULT 0;
ALTER TABLE analysis.comment_sample_daily ADD COLUMN held bigint NOT NULL DEFAULT 0;

-- The read reason in the agents' view (a new last column).
CREATE OR REPLACE VIEW agent.items WITH (security_barrier) AS
SELECT (a.created_at AT TIME ZONE 'Asia/Baghdad')::date AS day, a.created_at, a.platform,
       a.source_id, a.kind, a.content_id, a.lang, a.dialect, a.sentiment, a.sentiment_score,
       a.intent, a.emotion, a.toxicity, a.spam, a.sarcasm, a.urgent, a.topics, a.keywords,
       a.model, a.ad_type, a.legal, au.bot AS author_bot,
       sa.handle AS source_handle, coalesce(sa.display_name, c.source_name) AS source_name,
       c.author_id, aa.handle AS author_handle, aa.display_name AS author_name,
       c.read_reason
FROM analysis.analyses a
LEFT JOIN analysis.authors au ON au.platform = a.platform AND au.author_key = a.author_key
LEFT JOIN analysis.content_items c ON c.created_at = a.created_at AND c.content_id = a.content_id
LEFT JOIN analysis.accounts sa ON sa.account_id = a.source_id
LEFT JOIN analysis.accounts aa ON aa.account_id = c.author_id
WHERE a.is_current AND (EXISTS (SELECT 1 FROM analysis.client_roles r JOIN analysis.client_sources cs ON cs.client_id = r.client_id
                 WHERE r.role_name = current_user AND cs.source_id = a.source_id) OR EXISTS (
      SELECT 1 FROM analysis.entity_mentions m
      WHERE m.content_id = a.content_id AND m.created_at = a.created_at
        AND EXISTS (SELECT 1 FROM analysis.client_roles r JOIN analysis.client_entities ce ON ce.client_id = r.client_id
                 WHERE r.role_name = current_user AND ce.entity_id = m.entity_id)));

-- +goose Down
DROP VIEW agent.items;
CREATE VIEW agent.items WITH (security_barrier) AS
SELECT (a.created_at AT TIME ZONE 'Asia/Baghdad')::date AS day, a.created_at, a.platform,
       a.source_id, a.kind, a.content_id, a.lang, a.dialect, a.sentiment, a.sentiment_score,
       a.intent, a.emotion, a.toxicity, a.spam, a.sarcasm, a.urgent, a.topics, a.keywords,
       a.model, a.ad_type, a.legal, au.bot AS author_bot,
       sa.handle AS source_handle, coalesce(sa.display_name, c.source_name) AS source_name,
       c.author_id, aa.handle AS author_handle, aa.display_name AS author_name
FROM analysis.analyses a
LEFT JOIN analysis.authors au ON au.platform = a.platform AND au.author_key = a.author_key
LEFT JOIN analysis.content_items c ON c.created_at = a.created_at AND c.content_id = a.content_id
LEFT JOIN analysis.accounts sa ON sa.account_id = a.source_id
LEFT JOIN analysis.accounts aa ON aa.account_id = c.author_id
WHERE a.is_current AND (EXISTS (SELECT 1 FROM analysis.client_roles r JOIN analysis.client_sources cs ON cs.client_id = r.client_id
                 WHERE r.role_name = current_user AND cs.source_id = a.source_id) OR EXISTS (
      SELECT 1 FROM analysis.entity_mentions m
      WHERE m.content_id = a.content_id AND m.created_at = a.created_at
        AND EXISTS (SELECT 1 FROM analysis.client_roles r JOIN analysis.client_entities ce ON ce.client_id = r.client_id
                 WHERE r.role_name = current_user AND ce.entity_id = m.entity_id)));
-- +goose StatementBegin
DO $$
DECLARE r text;
BEGIN
  FOR r IN SELECT role_name FROM analysis.client_roles JOIN pg_roles ON rolname = role_name LOOP
    EXECUTE format('GRANT SELECT ON agent.items TO %I', r);
  END LOOP;
END $$;
-- +goose StatementEnd
ALTER TABLE analysis.comment_sample_daily DROP COLUMN held;
ALTER TABLE analysis.comment_sample_daily DROP COLUMN read_sample;
ALTER TABLE analysis.comment_sample_daily DROP COLUMN read_top;
ALTER TABLE analysis.comment_sample_daily DROP COLUMN read_hot;
ALTER TABLE analysis.comment_sample_daily DROP COLUMN read_brand;
DROP TABLE analysis.comment_rank_todo;
DROP TABLE analysis.comment_ranks;
DROP TABLE analysis.comment_holds;
ALTER TABLE analysis.content_items DROP COLUMN read_reason;
