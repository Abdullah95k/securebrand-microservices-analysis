-- How much video sound arrived a day, and how many videos hang under a
-- Kurdish post, from the platform's ClickHouse (database securebrand), which
-- holds November 2026. For sizing the speech-to-text servers. The same from
-- our own PostgreSQL, for the days the new server collects:
-- sound-volume.sql.
--
-- ClickHouse SQL. Read-only; it prints counts and hours, no text, no names,
-- no IDs. It reads a few columns of media_ready, media_analysis, posts and
-- item_analysis once each and no comment. Run it at a quiet time, with the
-- read-only login's limits (2 threads, 4 GB, 600 s).
--
-- hours: the videos' sound, at most 10 minutes each (max_seconds), of those
-- whose length is known (with_length). A file without a length takes its
-- post's. If with_length is far below videos, the hours are too low by that
-- share.
-- hours_a_day: over the days that had such a video. busiest_day: the hours of
-- the day with the most.
-- kurdish_posts: videos whose post was read as Sorani (ckb) or Kurmanji (kmr).
--
-- outcome: what became of a file handed to us. "all posts with a video"
-- counts posts instead, by their first day, whether or not the file was
-- handed over: the most there can be. Don't add it to the others.
--
-- Cores for 100 hours a day, busy all day, from the speeds measured on 3 CPU
-- cores: Cohere 2.0 3.2, nano 2.4, today's Whisper 6.0. Add about 40% to
-- leave 30% spare. Captions need no speech to text.
WITH
  files AS (
    SELECT platform, id, any(owner_id) AS owner, max(duration_ms) AS file_ms, min(coalesce(stored_at, observed_at)) AS at
    FROM securebrand.media_ready
    WHERE type = 'video' AND role IN ('content', 'attachment')
    GROUP BY platform, id),
  results AS (
    SELECT platform, id, argMax(transcript_source, version) AS source
    FROM securebrand.media_analysis
    WHERE type = 'video' AND purpose != 'audit'
    GROUP BY platform, id),
  kurdish AS (
    SELECT platform, id, 1 AS yes
    FROM securebrand.item_analysis
    WHERE lang IN ('ckb', 'kmr') AND purpose != 'audit'
    GROUP BY platform, id),
  video_posts AS (
    SELECT platform, id, max(video_duration_ms) AS post_ms, min(observed_at) AS at
    FROM securebrand.posts
    WHERE video_duration_ms > 0
    GROUP BY platform, id),
  v AS (
    SELECT f.platform AS platform, toDate(f.at, 'Asia/Baghdad') AS day,
      multiIf(r.id = '', 'not analysed',
        r.source = 'platform_captions', 'captions',
        r.source IN ('', 'none'), 'frames only',
        'speech to text') AS outcome,
      if(coalesce(f.file_ms, 0) > 0, f.file_ms, coalesce(p.post_ms, 0)) AS ms,
      k.yes AS is_kurdish
    FROM files AS f
    LEFT JOIN results AS r ON r.platform = f.platform AND r.id = f.id
    LEFT JOIN video_posts AS p ON p.platform = f.platform AND p.id = f.owner
    LEFT JOIN kurdish AS k ON k.platform = f.platform AND k.id = f.owner
    UNION ALL
    SELECT p.platform, toDate(p.at, 'Asia/Baghdad'), 'all posts with a video', p.post_ms, k.yes
    FROM video_posts AS p
    LEFT JOIN kurdish AS k ON k.platform = p.platform AND k.id = p.id),
  days AS (
    SELECT if(grouping(platform) = 1, 'all', toString(platform)) AS place, outcome, day, count() AS n,
      countIf(ms > 0) AS known, sum(least(ms, 600000)) / 3600000 AS h,
      quantileExactIfState(0.5)(toInt64(least(ms, 600000)), ms > 0) AS middle, sum(is_kurdish) AS k
    FROM v
    GROUP BY GROUPING SETS ((platform, outcome, day), (outcome, day)))
SELECT place AS platform, outcome, count() AS days, sum(n) AS videos, sum(known) AS with_length,
  round(sum(h), 1) AS hours, round(sum(h) / count(), 1) AS hours_a_day, round(max(h), 1) AS busiest_day,
  round(quantileExactIfMerge(0.5)(middle) / 1000) AS median_seconds, sum(k) AS kurdish_posts
FROM days
GROUP BY place, outcome
ORDER BY place = 'all', place, outcome;
