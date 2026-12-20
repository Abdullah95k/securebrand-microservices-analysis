-- +goose Up
-- Accounts by name (the owner, 20 December 2026: "Show the names and all
-- information of all accounts/pages not just codes", replacing the rule
-- that kept authors to their IDs). Every account the contract names - a
-- post's account and author, a comment's author, accounts a post mentions,
-- tags or has as co-authors - with its latest handle and display name.
-- The agent views show the source's and the author's handle and name next
-- to their IDs. A comment whose author the platform hides stays without
-- one: the platform never sends it.
CREATE TABLE analysis.accounts (
    account_id    text PRIMARY KEY,   -- "<platform>:account:<native id>", or fbs's "fb:page:<id>"
    platform      text NOT NULL,
    handle        text,
    display_name  text,
    url           text,
    first_seen_at timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now()
);

-- New columns go at the end, so OR REPLACE keeps every client role's grant.
CREATE OR REPLACE VIEW agent.mentions WITH (security_barrier) AS
SELECT m.day, m.created_at, m.platform, m.source_id, m.kind, m.content_id,
       m.entity_id, m.name AS entity_name, m.entity_type, m.sentiment, m.score,
       m.aspect, m.origin, m.topics, m.lang, m.intent, au.bot AS author_bot,
       sa.handle AS source_handle, coalesce(sa.display_name, c.source_name) AS source_name,
       c.author_id, aa.handle AS author_handle, aa.display_name AS author_name
FROM analysis.entity_mentions m
LEFT JOIN analysis.authors au ON au.platform = m.platform AND au.author_key = m.author_key
LEFT JOIN analysis.content_items c ON c.created_at = m.created_at AND c.content_id = m.content_id
LEFT JOIN analysis.accounts sa ON sa.account_id = m.source_id
LEFT JOIN analysis.accounts aa ON aa.account_id = c.author_id
WHERE EXISTS (SELECT 1 FROM analysis.client_roles r JOIN analysis.client_entities ce ON ce.client_id = r.client_id
                 WHERE r.role_name = current_user AND ce.entity_id = m.entity_id) OR EXISTS (SELECT 1 FROM analysis.client_roles r JOIN analysis.client_sources cs ON cs.client_id = r.client_id
                 WHERE r.role_name = current_user AND cs.source_id = m.source_id);

CREATE OR REPLACE VIEW agent.items WITH (security_barrier) AS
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

CREATE OR REPLACE VIEW agent.texts WITH (security_barrier) AS
SELECT c.content_id, (c.created_at AT TIME ZONE 'Asia/Baghdad')::date AS day, c.created_at,
       c.platform, c.source_id, c.kind, analysis.mask_pii(c.text) AS text,
       analysis.ar_normalize(c.text) AS search_norm, au.bot AS author_bot,
       sa.handle AS source_handle, coalesce(sa.display_name, c.source_name) AS source_name,
       c.author_id, aa.handle AS author_handle, aa.display_name AS author_name
FROM analysis.content_items c
LEFT JOIN analysis.authors au ON au.platform = c.platform AND au.author_key = c.author_key
LEFT JOIN analysis.accounts sa ON sa.account_id = c.source_id
LEFT JOIN analysis.accounts aa ON aa.account_id = c.author_id
WHERE c.status <> 'redacted' AND c.text IS NOT NULL
  AND (EXISTS (SELECT 1 FROM analysis.client_roles r JOIN analysis.client_sources cs ON cs.client_id = r.client_id
                 WHERE r.role_name = current_user AND cs.source_id = c.source_id) OR EXISTS (
       SELECT 1 FROM analysis.entity_mentions m
       WHERE m.content_id = c.content_id AND m.created_at = c.created_at
         AND EXISTS (SELECT 1 FROM analysis.client_roles r JOIN analysis.client_entities ce ON ce.client_id = r.client_id
                 WHERE r.role_name = current_user AND ce.entity_id = m.entity_id)));

-- +goose Down
-- The old views have fewer columns: dropped and made again, and granted
-- again to the agent roles.
DROP VIEW agent.items;
DROP VIEW agent.texts;
DROP VIEW agent.mentions;
CREATE VIEW agent.mentions WITH (security_barrier) AS
SELECT m.day, m.created_at, m.platform, m.source_id, m.kind, m.content_id,
       m.entity_id, m.name AS entity_name, m.entity_type, m.sentiment, m.score,
       m.aspect, m.origin, m.topics, m.lang, m.intent, au.bot AS author_bot
FROM analysis.entity_mentions m
LEFT JOIN analysis.authors au ON au.platform = m.platform AND au.author_key = m.author_key
WHERE EXISTS (SELECT 1 FROM analysis.client_roles r JOIN analysis.client_entities ce ON ce.client_id = r.client_id
                 WHERE r.role_name = current_user AND ce.entity_id = m.entity_id) OR EXISTS (SELECT 1 FROM analysis.client_roles r JOIN analysis.client_sources cs ON cs.client_id = r.client_id
                 WHERE r.role_name = current_user AND cs.source_id = m.source_id);

CREATE VIEW agent.items WITH (security_barrier) AS
SELECT (a.created_at AT TIME ZONE 'Asia/Baghdad')::date AS day, a.created_at, a.platform,
       a.source_id, a.kind, a.content_id, a.lang, a.dialect, a.sentiment, a.sentiment_score,
       a.intent, a.emotion, a.toxicity, a.spam, a.sarcasm, a.urgent, a.topics, a.keywords,
       a.model, a.ad_type, a.legal, au.bot AS author_bot
FROM analysis.analyses a
LEFT JOIN analysis.authors au ON au.platform = a.platform AND au.author_key = a.author_key
WHERE a.is_current AND (EXISTS (SELECT 1 FROM analysis.client_roles r JOIN analysis.client_sources cs ON cs.client_id = r.client_id
                 WHERE r.role_name = current_user AND cs.source_id = a.source_id) OR EXISTS (
      SELECT 1 FROM analysis.entity_mentions m
      WHERE m.content_id = a.content_id AND m.created_at = a.created_at
        AND EXISTS (SELECT 1 FROM analysis.client_roles r JOIN analysis.client_entities ce ON ce.client_id = r.client_id
                 WHERE r.role_name = current_user AND ce.entity_id = m.entity_id)));

CREATE VIEW agent.texts WITH (security_barrier) AS
SELECT c.content_id, (c.created_at AT TIME ZONE 'Asia/Baghdad')::date AS day, c.created_at,
       c.platform, c.source_id, c.kind, analysis.mask_pii(c.text) AS text,
       analysis.ar_normalize(c.text) AS search_norm, au.bot AS author_bot
FROM analysis.content_items c
LEFT JOIN analysis.authors au ON au.platform = c.platform AND au.author_key = c.author_key
WHERE c.status <> 'redacted' AND c.text IS NOT NULL
  AND (EXISTS (SELECT 1 FROM analysis.client_roles r JOIN analysis.client_sources cs ON cs.client_id = r.client_id
                 WHERE r.role_name = current_user AND cs.source_id = c.source_id) OR EXISTS (
       SELECT 1 FROM analysis.entity_mentions m
       WHERE m.content_id = c.content_id AND m.created_at = c.created_at
         AND EXISTS (SELECT 1 FROM analysis.client_roles r JOIN analysis.client_entities ce ON ce.client_id = r.client_id
                 WHERE r.role_name = current_user AND ce.entity_id = m.entity_id)));

-- +goose StatementBegin
DO $$
DECLARE r text;
BEGIN
  FOR r IN SELECT role_name FROM analysis.client_roles JOIN pg_roles ON rolname = role_name LOOP
    EXECUTE format('GRANT SELECT ON agent.items, agent.texts, agent.mentions TO %I', r);
  END LOOP;
END $$;
-- +goose StatementEnd
DROP TABLE analysis.accounts;
