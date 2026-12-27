package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// lockAuthors keeps bot scoring to one run at a time.
const lockAuthors = 4200104

// BotScorer turns an author's signals into a score, a level and reasons.
type BotScorer func(core.AuthorSignals) (score int, level string, reasons []string)

// BotRun summarises a scoring run.
type BotRun struct {
	Scored, Flagged, Changed int
}

// authorSignals computes the behaviour of every author with at least
// minItems items since since, and of smaller accounts that took part in
// coordination (pages replying on their own page excluded).
// Formulaic texts (contest entries, prayers, tags) never count as
// repetition or coordination: thousands of people write the same "تم".
// Authors are people (personKey): a Facebook writer known only by a code
// is left out. Of the comments that were read and have left, the comment
// network has what is needed (audience_comments.read_flags): their time by
// the hour, and no key of their own for a person known by their handle, whose
// codes are then those stored (keys).
var authorSignals = `
WITH w AS MATERIALIZED (
  SELECT x.*, (created_at AT TIME ZONE $3)::date AS day, extract(hour FROM created_at AT TIME ZONE $3)::int AS hour FROM (
    SELECT c.platform, ` + personKey + ` AS author_key, c.author_key AS item_key, c.created_at, c.source_id,
         ` + threadKey(`coalesce(c.thread_id, c.content_id)`) + ` AS thread,
         CASE WHEN c.kind <> 'post' AND c.thread_id <> c.content_id THEN c.thread_id END AS post,
         analysis.text_key(c.text) AS th, ` + isLong + ` AS long, ` + isSentence + ` AS sentence,
         ` + isFormulaic + ` AS formulaic, ` + isSpammy + ` AS spammy, false AS with_post, false AS quick
    FROM analysis.content_items c ` + personJoin + `
    LEFT JOIN analysis.analyses a ON a.created_at = c.created_at AND a.content_id = c.content_id AND a.is_current
    WHERE c.created_at >= $1 AND c.author_key IS NOT NULL AND NOT c.author_is_source AND c.text IS NOT NULL AND c.status <> 'redacted'
    UNION ALL
    SELECT ` + platformOf("n.account_id") + `, convert_to(n.account_id, 'UTF8'),
         CASE WHEN NOT starts_with(n.account_id, '` + handlePrefix + `') THEN convert_to(n.account_id, 'UTF8') END,
         (e.day + make_interval(hours => e.read_flags & ` + strconv.Itoa(leftHour) + `)) AT TIME ZONE $3, o.account_id, e.read_thread, NULL,
         e.read_text, ` + leftFlag(leftLong) + `, ` + leftFlag(leftSentence) + `, ` + leftFlag(leftFormulaic) + `, ` + leftFlag(leftSpammy) + `,
         ` + leftFlag(leftPost) + `, ` + leftFlag(leftQuick) + `
    FROM analysis.audience_comments e
    JOIN analysis.account_numbers n ON n.num = e.commenter AND NOT starts_with(n.account_id, '` + codePrefix + `')
    JOIN analysis.account_numbers o ON o.num = e.owner
    WHERE e.read_text IS NOT NULL AND e.read_text <> analysis.text_key('') AND e.day >= ($1 AT TIME ZONE $3)::date) x
  WHERE author_key IS NOT NULL
),
-- Coordination: the same substantial text from at least $4 authors on
-- the same (Iraq) day. Long quotes repeated over weeks do not count.
ct AS (
  SELECT platform, th, day FROM w WHERE long AND NOT formulaic
  GROUP BY 1, 2, 3 HAVING count(DISTINCT author_key) >= $4),
wc AS MATERIALIZED (
  SELECT w.*, (ct.th IS NOT NULL) AS coord FROM w LEFT JOIN ct USING (platform, th, day)),
-- Scored: authors with at least $2 items, and low-volume accounts (2+
-- items) that took part in coordination (networks of accounts that each
-- post a little). An erased account's replacement is never scored: its
-- flags went with its erasure (D-098), and none are made again.
act AS (
  SELECT platform, author_key FROM wc WHERE position('\x3a6163636f756e743a6572617365643a'::bytea IN author_key) = 0
  GROUP BY 1, 2
  HAVING count(*) >= $2 OR (count(*) >= 2 AND bool_or(coord))),
aw AS MATERIALIZED (SELECT wc.* FROM wc JOIN act USING (platform, author_key)),
base AS (
  SELECT platform, author_key, count(*) AS items,
         count(DISTINCT day) AS active_days,
         count(DISTINCT source_id) AS sources,
         count(DISTINCT hour) AS active_hours,
         count(*) FILTER (WHERE spammy) AS spammy,
         count(*) FILTER (WHERE coord) AS coordinated,
         count(DISTINCT th) FILTER (WHERE coord) AS coordinated_texts,
         min(created_at) AS first_seen, max(created_at) AS last_seen,
         array_agg(DISTINCT item_key) FILTER (WHERE item_key IS NOT NULL) AS keys, bool_or(item_key IS NULL) AS by_handle
  FROM aw GROUP BY 1, 2),
hourly AS (
  SELECT platform, author_key, max(n) AS max_per_hour FROM (
    SELECT platform, author_key, count(*) AS n FROM aw GROUP BY 1, 2, day, hour) x
  GROUP BY 1, 2),
rep AS (
  SELECT platform, author_key, sum(n) AS repeated FROM (
    SELECT platform, author_key, th, count(*) AS n, count(DISTINCT thread) AS threads
    FROM aw WHERE sentence AND NOT formulaic GROUP BY 1, 2, 3) x
  WHERE threads >= 3 GROUP BY 1, 2),
fast AS (
  SELECT c.platform, c.author_key, count(*) AS base, count(*) FILTER (WHERE c.quick OR ` + isQuick + `) AS fast
  FROM aw c LEFT JOIN analysis.content_index p ON p.content_id = c.post
  WHERE c.with_post OR p.content_id IS NOT NULL GROUP BY 1, 2),
codes AS (
  SELECT convert_to('` + handlePrefix + `' || ` + handleHash("p.handle") + `, 'UTF8') AS author_key, array_agg(convert_to(p.account_id, 'UTF8')) AS keys
  FROM analysis.accounts p WHERE p.account_id LIKE '` + codePrefix + `%' AND p.handle <> '' AND EXISTS (SELECT 1 FROM base WHERE by_handle)
  GROUP BY 1)
SELECT b.platform, b.author_key, b.items, b.active_days, coalesce(h.max_per_hour, 0), b.sources, b.active_hours,
       coalesce(r.repeated, 0), b.coordinated, coalesce(f.fast, 0), coalesce(f.base, 0), b.spammy,
       b.first_seen, b.last_seen, b.coordinated_texts, CASE WHEN b.by_handle THEN coalesce(k.keys, b.keys, '{}') ELSE b.keys END
FROM base b
LEFT JOIN hourly h USING (platform, author_key)
LEFT JOIN rep r USING (platform, author_key)
LEFT JOIN fast f USING (platform, author_key)
LEFT JOIN codes k ON b.by_handle AND k.author_key = b.author_key`

// AuthorSignals returns the behaviour of the authors active since since.
func (s *Store) AuthorSignals(ctx context.Context, since time.Time, minItems, coordAuthors int) ([]core.AuthorSignals, error) {
	rows, err := s.DB.Query(ctx, authorSignals, since, minItems, s.Loc.String(), coordAuthors)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.AuthorSignals
	for rows.Next() {
		var a core.AuthorSignals
		var repeated, coordinated, fast, spammy int
		if err := rows.Scan(&a.Platform, &a.AuthorKey, &a.Items, &a.ActiveDays, &a.MaxPerHour, &a.Sources, &a.ActiveHours,
			&repeated, &coordinated, &fast, &a.FastBase, &spammy, &a.FirstSeen, &a.LastSeen, &a.CoordinatedTexts, &a.Keys); err != nil {
			return nil, err
		}
		n := float64(max(a.Items, 1))
		a.Repeated, a.Coordinated, a.Spammy = float64(repeated)/n, float64(coordinated)/n, float64(spammy)/n
		a.CoordinatedItems = coordinated
		if a.FastBase > 0 {
			a.Fast = float64(fast) / float64(a.FastBase)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ScoreAuthors scores every author active in the window and stores the
// result. When an author's bot level changes, the days of their items are
// rebuilt (rollups count bot items) and an AuthorFlag is published.
// Authors not active in the window keep their last level. An owner's
// override always wins over the score.
func (s *Store) ScoreAuthors(ctx context.Context, window time.Duration, minItems, coordAuthors int, score BotScorer) (BotRun, error) {
	var run BotRun
	sigs, err := s.AuthorSignals(ctx, time.Now().Add(-window), minItems, coordAuthors)
	if err != nil {
		return run, err
	}
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var locked bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, lockAuthors).Scan(&locked); err != nil {
			return err
		}
		if !locked {
			return nil // another replica is scoring
		}
		decided, err := codeOverrides(ctx, tx)
		if err != nil {
			return err
		}
		for _, a := range sigs {
			sc, level, reasons := score(a)
			if reasons == nil {
				reasons = []string{}
			}
			changed, flagged, err := writeAuthor(ctx, tx, a, sc, level, reasons, decided)
			if err != nil {
				return err
			}
			run.Scored++
			if flagged {
				run.Flagged++
			}
			if len(changed) > 0 {
				run.Changed++
			}
			for _, c := range changed {
				if err := s.authorChanged(ctx, tx, a.Platform, c.key, c.bot, sc, reasons); err != nil {
					return err
				}
			}
		}
		cleared, err := clearCodes(ctx, tx)
		if err != nil {
			return err
		}
		run.Changed += len(cleared)
		for _, key := range cleared {
			if err := s.authorChanged(ctx, tx, "facebook", key, "", 0, []string{}); err != nil {
				return err
			}
		}
		return nil
	})
	return run, err
}

// authorChange is a key whose bot level changed.
type authorChange struct {
	key []byte
	bot string
}

// writeAuthor stores an author's score and gives the keys whose level
// changed. A Facebook person counted by their handle has a row for each of
// their codes, so that every item finds its level by its own key: only
// when they are flagged or decided on, or where a row exists. A person's
// decision on one code (decided) holds for the others too.
func writeAuthor(ctx context.Context, tx pgx.Tx, a core.AuthorSignals, sc int, level string, reasons []string,
	decided map[string]string) (changed []authorChange, flagged bool, err error) {
	codes := len(a.Keys) != 1 || !bytes.Equal(a.Keys[0], a.AuthorKey)
	override, isDecided := decided[string(a.AuthorKey)]
	rows, err := tx.Query(ctx, `WITH old AS (SELECT author_key, bot FROM analysis.authors WHERE platform = $1 AND author_key = ANY($2::bytea[]))
		INSERT INTO analysis.authors AS t (platform, author_key, items, active_days, per_day, max_per_hour, sources,
			active_hours, repeated, coordinated, fast, spammy, score, level, reasons, first_seen, last_seen, scored_at, override)
		SELECT $1,k,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,now(), NULLIF($20::text, '')
		FROM unnest($2::bytea[]) k
		WHERE NOT $18 OR $14 <> '' OR $20 <> '' OR EXISTS (SELECT 1 FROM old WHERE old.author_key = k)
		ORDER BY k
		ON CONFLICT (platform, author_key) DO UPDATE SET items = EXCLUDED.items, active_days = EXCLUDED.active_days,
			per_day = EXCLUDED.per_day, max_per_hour = EXCLUDED.max_per_hour, sources = EXCLUDED.sources,
			active_hours = EXCLUDED.active_hours, repeated = EXCLUDED.repeated, coordinated = EXCLUDED.coordinated,
			fast = EXCLUDED.fast, spammy = EXCLUDED.spammy, score = EXCLUDED.score, level = EXCLUDED.level,
			reasons = EXCLUDED.reasons, first_seen = LEAST(t.first_seen, EXCLUDED.first_seen),
			last_seen = EXCLUDED.last_seen, scored_at = now(),
			override = CASE WHEN $19 THEN EXCLUDED.override ELSE t.override END
		RETURNING author_key, coalesce(bot, ''), coalesce((SELECT old.bot FROM old WHERE old.author_key = t.author_key), '')`,
		a.Platform, a.Keys, a.Items, a.ActiveDays, a.PerDay(), a.MaxPerHour, a.Sources, a.ActiveHours, a.Repeated,
		a.Coordinated, a.Fast, a.Spammy, sc, level, reasons, a.FirstSeen, a.LastSeen, codes, isDecided, override)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var c authorChange
		var before string
		if err := rows.Scan(&c.key, &c.bot, &before); err != nil {
			return nil, false, err
		}
		flagged = flagged || c.bot != ""
		if c.bot != before {
			changed = append(changed, c)
		}
	}
	return changed, flagged, rows.Err()
}

// codeOverrides gives the newest decision made on any code of each
// Facebook person counted by their handle ("" is back to the score).
func codeOverrides(ctx context.Context, tx pgx.Tx) (map[string]string, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT ON (1) $2 || `+handleHash("p.handle")+`, coalesce(o.override, '')
		FROM (SELECT id, override, decided_at, CASE WHEN position(convert_to($1, 'UTF8') IN author_key) = 1
				THEN convert_from(author_key, 'UTF8') END AS account_id
			FROM analysis.author_overrides WHERE platform = 'facebook') o
		JOIN analysis.accounts p ON p.account_id = o.account_id AND replace(p.handle, '.', '') <> ''
		ORDER BY 1, o.decided_at DESC, o.id DESC`, codePrefix, handlePrefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var person, override string
		if err := rows.Scan(&person, &override); err != nil {
			return nil, err
		}
		out[person] = override
	}
	return out, rows.Err()
}

// clearCodes takes the level off the codes without a handle that were
// scored as people before 25 Dec 2026, unless a person decided on them.
func clearCodes(ctx context.Context, tx pgx.Tx) ([][]byte, error) {
	rows, err := tx.Query(ctx, `UPDATE analysis.authors a SET score = 0, level = '', reasons = '{}', scored_at = now()
		WHERE a.platform = 'facebook' AND a.bot IS NOT NULL AND a.override IS NULL AND position(convert_to($1, 'UTF8') IN a.author_key) = 1
			AND NOT EXISTS (SELECT 1 FROM analysis.accounts p WHERE p.handle <> ''
				AND p.account_id = CASE WHEN position(convert_to($1, 'UTF8') IN a.author_key) = 1 THEN convert_from(a.author_key, 'UTF8') END)
		RETURNING a.author_key`, codePrefix)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[[]byte])
}

// OverrideAuthor records a person's decision on an author: "bot",
// "human" (not a bot), or "" (back to the score). Every decision is
// logged in author_overrides with who made it, when, why and the level
// before and after, whether or not it changed the level.
func (s *Store) OverrideAuthor(ctx context.Context, platform string, key []byte, override, by, note string) error {
	if override != "" && override != "bot" && override != "human" {
		return fmt.Errorf("override %q: want bot, human or none", override)
	}
	if strings.TrimSpace(by) == "" {
		return errors.New("override: say who decides (by)")
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var before *string
		err := tx.QueryRow(ctx, `SELECT bot FROM analysis.authors WHERE platform = $1 AND author_key = $2 FOR UPDATE`, platform, key).Scan(&before)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var after *string
		var score int
		var reasons []string
		if err := tx.QueryRow(ctx, `INSERT INTO analysis.authors (platform, author_key, override) VALUES ($1, $2, NULLIF($3, ''))
			ON CONFLICT (platform, author_key) DO UPDATE SET override = EXCLUDED.override
			RETURNING bot, score, reasons`, platform, key, override).Scan(&after, &score, &reasons); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO analysis.author_overrides (platform, author_key, override, bot_before, bot_after, decided_by, note)
			VALUES ($1, $2, NULLIF($3, ''), $4, $5, $6, NULLIF($7, ''))`, platform, key, override, before, after, strings.TrimSpace(by),
			strings.TrimSpace(note)); err != nil {
			return err
		}
		if deref(before) == deref(after) {
			return nil
		}
		return s.authorChanged(ctx, tx, platform, key, deref(after), score, reasons)
	})
}

// authorChanged rebuilds the days of the author's items and publishes the
// new level.
func (s *Store) authorChanged(ctx context.Context, tx pgx.Tx, platform string, key []byte, bot string, score int, reasons []string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO analysis.rollup_dirty (day)
		SELECT DISTINCT (created_at AT TIME ZONE $3)::date FROM analysis.analyses WHERE platform = $1 AND author_key = $2 AND is_current
		ON CONFLICT (day) DO UPDATE SET marked_at = now()`, platform, key, s.Loc.String()); err != nil {
		return err
	}
	// Published only for authors known by their contract account ID (items
	// read through the contract); fbs's pseudonymous keys stay in Postgres,
	// and an erased account's replacement ID gets no flag (D-098).
	id := string(key)
	if ownerKind(id) != "account" || core.IsReplacementID(id) {
		return nil
	}
	names, err := accountNames(ctx, tx, id)
	if err != nil {
		return err
	}
	now := time.Now()
	return outbox(ctx, tx, topics.AnalysisAuthor, id, &analysisv1.AuthorFlag{
		EventId: fmt.Sprintf("%s:%d", id, now.UnixMilli()), Platform: core.PlatformCode(id), AuthorId: id,
		Bot: bot, Score: int32(score), Reasons: reasons, ScoredAt: timestamppb.New(now),
		AuthorHandle: names[id].handle, AuthorName: names[id].name})
}

// AuthorBot returns an author's bot level in effect ("" when not flagged).
func authorBot(ctx context.Context, tx pgx.Tx, platform string, key []byte) (string, error) {
	if len(key) == 0 {
		return "", nil
	}
	var bot *string
	err := tx.QueryRow(ctx, `SELECT bot FROM analysis.authors WHERE platform = $1 AND author_key = $2`, platform, key).Scan(&bot)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return deref(bot), err
}

// AuthorRow is an author as the owner reviews it (the key is the
// pseudonymous HMAC, never a platform id).
type AuthorRow struct {
	Platform string
	Key      []byte
	Items    int
	PerDay   float64
	Score    int
	Bot      string
	Override string
	Reasons  []string
	ScoredAt *time.Time
	LastSeen *time.Time
}

// Authors lists flagged authors (or all scored ones), highest score first.
func (s *Store) Authors(ctx context.Context, flaggedOnly bool, limit int) ([]AuthorRow, error) {
	rows, err := s.DB.Query(ctx, `SELECT platform, author_key, items, per_day, score, coalesce(bot, ''), coalesce(override, ''), reasons,
		scored_at, last_seen FROM analysis.authors WHERE NOT $1 OR bot IS NOT NULL ORDER BY score DESC, items DESC LIMIT $2`, flaggedOnly, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuthorRow
	for rows.Next() {
		var a AuthorRow
		if err := rows.Scan(&a.Platform, &a.Key, &a.Items, &a.PerDay, &a.Score, &a.Bot, &a.Override, &a.Reasons, &a.ScoredAt, &a.LastSeen); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// OverrideRow is one logged decision on an author.
type OverrideRow struct {
	Platform                string
	Key                     []byte
	Override, Before, After string
	By, Note                string
	At                      time.Time
}

// AuthorOverrides lists the decision log, newest first; key filters one
// author (nil for all).
func (s *Store) AuthorOverrides(ctx context.Context, key []byte, limit int) ([]OverrideRow, error) {
	rows, err := s.DB.Query(ctx, `SELECT platform, author_key, coalesce(override, ''), coalesce(bot_before, ''), coalesce(bot_after, ''),
		decided_by, coalesce(note, ''), decided_at FROM analysis.author_overrides
		WHERE $1::bytea IS NULL OR author_key = $1 ORDER BY decided_at DESC, id DESC LIMIT $2`, key, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OverrideRow
	for rows.Next() {
		var o OverrideRow
		if err := rows.Scan(&o.Platform, &o.Key, &o.Override, &o.Before, &o.After, &o.By, &o.Note, &o.At); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
