-- How much video sound arrives a day, and how many videos hang under a
-- Kurdish post. For sizing the speech-to-text servers (the master, 22 Dec
-- 2026), once the new server has collected a few days: it reads our own
-- PostgreSQL, which has nothing older. November 2026 is in ClickHouse only:
-- sound-volume-clickhouse.sql.
--
-- Read-only; it prints counts and hours, no text, no names, no IDs. It reads
-- the whole analyses table once, so run it at a quiet time.
--
-- hours: the videos' sound, at most 10 minutes each (max_seconds), of those
-- whose length the collector sent (with_length). If with_length is far below
-- videos, the hours are too low by that share.
-- kurdish_posts: videos whose post was read as Sorani (ckb) or Kurmanji (kmr).
--
-- Cores for 100 hours a day, busy all day, from the speeds measured on 3 CPU
-- cores: Cohere 2.0 3.2, nano 2.4, today's Whisper 6.0. Add about 40% to
-- leave 30% spare.
WITH lang AS (
  SELECT content_id, bool_or(lang IN ('ckb', 'kmr')) AS kurdish FROM analysis.analyses GROUP BY 1
), v AS (
  SELECT j.platform, (j.received_at AT TIME ZONE 'Asia/Baghdad')::date AS day, j.duration_ms, coalesce(l.kurdish, false) AS kurdish,
    CASE WHEN a.media_id IS NULL THEN 'not analysed'
         WHEN a.result->>'transcript_source' = 'platform_captions' THEN 'captions'
         WHEN coalesce(a.result->>'transcript_source', '') IN ('', 'none') THEN 'frames only'
         ELSE 'speech to text' END AS outcome
  FROM analysis.media_jobs j
  LEFT JOIN analysis.media_analyses a USING (media_id)
  LEFT JOIN lang l ON l.content_id = j.owner_content_id
  WHERE j.kind IN ('video', 'reel', 'comment_video'))
SELECT platform, day, outcome, count(*) AS videos,
  count(*) FILTER (WHERE duration_ms > 0) AS with_length,
  round(coalesce(sum(least(duration_ms, 600000)) FILTER (WHERE duration_ms > 0), 0) / 3600000.0, 2) AS hours,
  round(percentile_cont(0.5) WITHIN GROUP (ORDER BY least(duration_ms, 600000)) FILTER (WHERE duration_ms > 0) / 1000) AS median_seconds,
  count(*) FILTER (WHERE kurdish) AS kurdish_posts
FROM v GROUP BY 1, 2, 3 ORDER BY 1, 2, 3;
