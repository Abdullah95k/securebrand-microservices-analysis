package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// A daily total is rebuilt from the readings and mentions of its day that are
// here, and from what those of comments that have left added to it
// (analysis.<table>_left; LeaveComments).
type rollup struct {
	// table is under schema analysis; keys are its columns that say what is
	// counted (day first), sums those that are counted.
	table string
	keys  []string
	sums  []string
	// of counts the rows of {readings} or {mentions}, each with its day in
	// on_day: a SELECT of keys and sums, in this order, grouped.
	of string
}

const sentimentCounts = `count(*) FILTER (WHERE sentiment = 'positive'), count(*) FILTER (WHERE sentiment = 'negative'),
	count(*) FILTER (WHERE sentiment = 'neutral'), count(*) FILTER (WHERE sentiment = 'mixed')`

var rollups = []rollup{
	{"rollup_entity_daily", []string{"day", "entity_id", "platform", "source_id", "sentiment"}, []string{"mentions", "score_sum", "bot_mentions"},
		`SELECT m.on_day, m.entity_id, m.platform, m.source_id, m.sentiment, count(*), coalesce(sum(m.score), 0),
		   count(*) FILTER (WHERE au.bot IS NOT NULL)
		 FROM {mentions} m
		 LEFT JOIN analysis.authors au ON au.platform = m.platform AND au.author_key = m.author_key
		 WHERE m.entity_id IS NOT NULL
		 GROUP BY m.on_day, m.entity_id, m.platform, m.source_id, m.sentiment`},
	{"rollup_entity_topic_daily", []string{"day", "entity_id", "platform", "topic"}, []string{"mentions", "positive", "negative", "neutral", "mixed"},
		`SELECT m.on_day, entity_id, platform, t.topic, count(*), ` + sentimentCounts + `
		 FROM {mentions} m CROSS JOIN LATERAL unnest(coalesce(m.topics, '{}'::text[])) AS t(topic)
		 WHERE m.entity_id IS NOT NULL
		 GROUP BY m.on_day, entity_id, platform, t.topic`},
	{"rollup_topic_daily", []string{"day", "platform", "source_id", "topic"}, []string{"items", "positive", "negative", "neutral", "mixed"},
		`SELECT a.on_day, platform, source_id, t.topic, count(*), ` + sentimentCounts + `
		 FROM {readings} a CROSS JOIN LATERAL unnest(coalesce(a.topics, '{}'::text[])) AS t(topic)
		 GROUP BY a.on_day, platform, source_id, t.topic`},
	{"rollup_source_daily", []string{"day", "platform", "source_id", "kind"},
		[]string{"items", "positive", "negative", "neutral", "mixed", "complaints", "urgent", "score_sum", "ads", "legal", "bot_items"},
		`SELECT a.on_day, a.platform, a.source_id, a.kind, count(*), ` + sentimentCounts + `,
		   count(*) FILTER (WHERE intent = 'complaint'), count(*) FILTER (WHERE urgent), coalesce(sum(sentiment_score), 0),
		   count(*) FILTER (WHERE a.ad_type IS NOT NULL), count(*) FILTER (WHERE a.legal IS NOT NULL),
		   count(*) FILTER (WHERE au.bot IS NOT NULL)
		 FROM {readings} a
		 LEFT JOIN analysis.authors au ON au.platform = a.platform AND au.author_key = a.author_key
		 GROUP BY a.on_day, a.platform, a.source_id, a.kind`},
	{"rollup_flag_daily", []string{"day", "platform", "source_id", "flag"}, []string{"items", "bot_items"},
		`SELECT a.on_day, a.platform, a.source_id, f.flag, count(*), count(*) FILTER (WHERE au.bot IS NOT NULL)
		 FROM {readings} a
		 LEFT JOIN analysis.authors au ON au.platform = a.platform AND au.author_key = a.author_key
		 CROSS JOIN LATERAL unnest(coalesce(a.legal, '{}'::text[]) ||
		   CASE WHEN a.ad_type IS NOT NULL THEN ARRAY['ad_' || a.ad_type] ELSE '{}'::text[] END) AS f(flag)
		 GROUP BY a.on_day, a.platform, a.source_id, f.flag`},
}

// from is the counting SELECT over these rows.
func (r rollup) from(readings, mentions string) string {
	return strings.NewReplacer("{readings}", readings, "{mentions}", mentions).Replace(r.of)
}

func (r rollup) columns() string {
	return strings.Join(append(append([]string{}, r.keys...), r.sums...), ", ")
}

// add adds to the sums of the rows there already (ON CONFLICT).
func (r rollup) add(table string) string {
	sets := make([]string, len(r.sums))
	for i, c := range r.sums {
		sets[i] = c + " = " + table + "." + c + " + EXCLUDED." + c
	}
	return `ON CONFLICT (` + strings.Join(r.keys, ", ") + `) DO UPDATE SET ` + strings.Join(sets, ", ")
}

// RecomputeDirtyDays rebuilds the daily rollups of up to limit days marked
// dirty, oldest mark first, each from the current analyses and mentions of
// that day (in the store's timezone). A day marked again while it is being
// rebuilt stays dirty for the next round. It returns the days rebuilt.
func (s *Store) RecomputeDirtyDays(ctx context.Context, limit int, settle time.Duration) (int, error) {
	rows, err := s.DB.Query(ctx, `SELECT day, marked_at FROM analysis.rollup_dirty
		WHERE marked_at <= now() - make_interval(secs => $2) ORDER BY marked_at LIMIT $1`, limit, settle.Seconds())
	if err != nil {
		return 0, err
	}
	type dirty struct {
		day    time.Time
		marked time.Time
	}
	var days []dirty
	for rows.Next() {
		var d dirty
		if err := rows.Scan(&d.day, &d.marked); err != nil {
			rows.Close()
			return 0, err
		}
		days = append(days, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, d := range days {
		if err := s.RecomputeDay(ctx, d.day); err != nil {
			return 0, err
		}
		if _, err := s.DB.Exec(ctx, `DELETE FROM analysis.rollup_dirty WHERE day = $1 AND marked_at = $2`, d.day, d.marked); err != nil {
			return 0, err
		}
	}
	return len(days), nil
}

// RecomputeDay rebuilds every rollup of one day.
func (s *Store) RecomputeDay(ctx context.Context, day time.Time) error {
	from := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, s.Loc)
	to := from.AddDate(0, 0, 1)
	d := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		// Replicas may rebuild the same day at once: one at a time.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(4200102, $1)`, int32(d.Unix()/86400)); err != nil {
			return err
		}
		// The erasures applied so far need no more from this day once it is
		// rebuilt: what follows reads their changes.
		if _, err := tx.Exec(ctx, `DELETE FROM analysis.erasure_waits WHERE kind = $1 AND ref = $2`, waitDay, d.Format(time.DateOnly)); err != nil {
			return err
		}
		const ofDay = ` WHERE created_at >= $2 AND created_at < $3`
		for _, r := range rollups {
			if _, err := tx.Exec(ctx, `DELETE FROM analysis.`+r.table+` WHERE day = $1`, d); err != nil {
				return err
			}
			// What is here and what has left are read by one statement: a
			// comment that leaves meanwhile is counted once.
			sums := make([]string, len(r.sums))
			for i, c := range r.sums {
				sums[i] = "sum(" + c + ")"
			}
			keys := strings.Join(r.keys, ", ")
			if _, err := tx.Exec(ctx, `INSERT INTO analysis.`+r.table+` (`+r.columns()+`)
				WITH here (`+r.columns()+`) AS (`+r.from(
				`(SELECT *, $1::date AS on_day FROM analysis.analyses`+ofDay+` AND is_current)`,
				`(SELECT *, $1::date AS on_day FROM analysis.entity_mentions`+ofDay+`)`)+`)
				SELECT `+keys+`, `+strings.Join(sums, ", ")+` FROM (
					SELECT * FROM here UNION ALL SELECT `+r.columns()+` FROM analysis.`+r.table+`_left WHERE day = $1) x
				GROUP BY `+keys, d, from, to); err != nil {
				return fmt.Errorf("%s: %w", r.table, err)
			}
		}
		return nil
	})
}

// addLeft adds what comments about to leave count for (their creation times
// $1 and IDs $2) to the totals kept of those that have left.
func (s *Store) addLeft(ctx context.Context, tx pgx.Tx, ats []time.Time, ids []string) error {
	const of = ` JOIN unnest($1::timestamptz[], $2::text[]) AS k(at, id) ON x.created_at = k.at AND x.content_id = k.id`
	const onDay = `(SELECT x.*, (x.created_at AT TIME ZONE $3)::date AS on_day FROM analysis.`
	for _, r := range rollups {
		left := "analysis." + r.table + "_left"
		if _, err := tx.Exec(ctx, `INSERT INTO `+left+` AS l (`+r.columns()+`) `+
			r.from(onDay+`analyses x`+of+` WHERE x.is_current)`, onDay+`entity_mentions x`+of+`)`)+` `+r.add("l"),
			ats, ids, s.Loc.String()); err != nil {
			return fmt.Errorf("%s: %w", left, err)
		}
	}
	return nil
}

// moveLeft puts what comments that have left count for under another value of
// a key: an erased account's pages under its replacement (source_id), a merged
// entity or topic under the one it is now (entity_id, topic). With nil they
// count for none any more. Their days are to be rebuilt.
func moveLeft(ctx context.Context, tx pgx.Tx, column, from string, into *string) error {
	for _, r := range rollups {
		if !slices.Contains(r.keys, column) {
			continue
		}
		left, columns := "analysis."+r.table+"_left", r.columns()
		if _, err := tx.Exec(ctx, `INSERT INTO analysis.rollup_dirty (day) SELECT DISTINCT day FROM `+left+` WHERE `+column+` = $1
			ON CONFLICT (day) DO UPDATE SET marked_at = now()`, from); err != nil {
			return fmt.Errorf("%s: %w", left, err)
		}
		if _, err := tx.Exec(ctx, `WITH d AS (DELETE FROM `+left+` WHERE `+column+` = $1 RETURNING *)
			INSERT INTO `+left+` AS l (`+columns+`) SELECT `+strings.Replace(columns, column, "$2::text", 1)+` FROM d WHERE $2::text IS NOT NULL `+
			r.add("l"), from, into); err != nil {
			return fmt.Errorf("%s: %w", left, err)
		}
	}
	return nil
}
