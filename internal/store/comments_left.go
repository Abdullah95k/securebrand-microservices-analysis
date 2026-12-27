package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// Comments that were read leave once every AI route is done with them and the
// platform's ClickHouse is proven to have them and their readings
// (analysis.comments.read_leaves; the owner, 27 Dec 2026). ReadComments gives
// them with what the proof needs, LeaveComments takes them away. What this
// database still needs of them stays, for a time or for good:
//   - the daily totals and the topics' use, added up (addLeft, addTopicUses);
//   - for some weeks, in 16 bytes each, that they were read with this text,
//     and how their writers behaved and wrote (analysis.audience_comments,
//     which has a row for every comment, read or not);
//   - in their post's ranking, that they were read, or deleted.
//
// Posts, vectors and what was read in pictures and videos never go.

// ReadComment is a comment whose reading is done.
type ReadComment struct {
	ID        string
	CreatedAt time.Time
	FirstSeen time.Time
	Text      string
	// Version is its record's (envelope.version).
	Version int64
	// Read: it has a current reading, made at AnalyzedAt of the input
	// InputHash and published as ReadingVersion; a reading taken over was
	// published before, under another version. Without one there was nothing
	// in it to read.
	Read           bool
	AnalyzedAt     time.Time
	InputHash      []byte
	ReadingVersion int64
	TakenOver      bool

	// textHash and version are the index row's: unchanged, nothing has
	// happened to the comment since it was looked up.
	textHash []byte
	version  int32
}

// Observed is when its record was seen by the collector, at the latest: a
// record's version is that time in microseconds, and a comment held first was
// stored here long after.
func (c ReadComment) Observed() time.Time {
	if at := time.UnixMicro(c.Version); at.Year() >= 2020 && at.Before(c.FirstSeen) {
		return at
	}
	return c.FirstSeen
}

// done is that nothing is left to do for the comment of the index row i: it
// was read, or had nothing to read, it waits on no route, none gave up on it,
// and no picture of it waits.
const done = `i.state IN ('analyzed', 'skipped')
	AND NOT EXISTS (SELECT 1 FROM analysis.analysis_queue q WHERE q.content_id = i.content_id)
	AND NOT EXISTS (SELECT 1 FROM analysis.dead_letters d WHERE d.content_id = i.content_id)
	AND NOT EXISTS (SELECT 1 FROM analysis.media_jobs m WHERE m.owner_content_id = i.content_id AND m.state = 'pending')`

// byIndexOnly keeps the planner from reading whole tables for the few
// thousand rows a transaction is about.
const byIndexOnly = `SET LOCAL enable_hashjoin = off; SET LOCAL enable_mergejoin = off`

// ReadComments looks at the next n items by ID after one, and gives the
// comments among them that were first seen before a time and are done; last is
// the last ID looked at, "" at the end. With counted, only those that came on a
// day the keyword discovery has counted (or before the first of them): it
// reads the comments of a day in the night after.
func (s *Store) ReadComments(ctx context.Context, after string, n int, before time.Time, counted bool) (out []ReadComment, last string, err error) {
	err = pgx.BeginTxFunc(ctx, s.DB, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, byIndexOnly); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(content_id), '') FROM (
				SELECT content_id FROM analysis.content_index WHERE content_id > $1 ORDER BY content_id LIMIT $2) x`, after, n).Scan(&last); err != nil || last == "" {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT i.content_id, i.created_at, c.first_seen_at, coalesce(c.text, ''), c.content_version,
				a.version IS NOT NULL, coalesce(a.analyzed_at, c.first_seen_at), coalesce(a.input_hash, ''), coalesce(a.version, 0), a.taken_from IS NOT NULL, i.text_hash, i.analysis_version
			FROM analysis.content_index i
			JOIN analysis.content_items c ON c.created_at = i.created_at AND c.content_id = i.content_id
			LEFT JOIN analysis.analyses a ON a.created_at = i.created_at AND a.content_id = i.content_id AND a.is_current
			WHERE i.content_id > $1 AND i.content_id <= $2 AND split_part(i.content_id, ':', 2) <> 'post' AND `+done+`
				AND c.kind <> 'post' AND c.content_version > 0 AND c.status <> 'redacted' AND c.first_seen_at < $3
				AND (NOT $4 OR (c.first_seen_at AT TIME ZONE $5)::date < (SELECT min(day) FROM analysis.keyword_discovery_days)
					OR (c.first_seen_at AT TIME ZONE $5)::date = ANY(ARRAY(SELECT day FROM analysis.keyword_discovery_days)))
			ORDER BY i.content_id`, after, last, before, counted, s.Loc.String())
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (c ReadComment, err error) {
			return c, r.Scan(&c.ID, &c.CreatedAt, &c.FirstSeen, &c.Text, &c.Version, &c.Read, &c.AnalyzedAt, &c.InputHash, &c.ReadingVersion, &c.TakenOver,
				&c.textHash, &c.version)
		})
		return err
	})
	if err != nil {
		return nil, "", fmt.Errorf("comments read: %w", err)
	}
	return out, last, nil
}

// ReadPass is one pass over the comments that were read
// (analysis.read_comment_passes).
type ReadPass struct {
	Started time.Time
	// After is the last ID looked at.
	After string
	// Comments were looked up; ClickHouse has what it needs of There, not the
	// comment of NoComment, and not the reading of NoReading. Recent and
	// RecentOpen are all, and those it lacks, of those first seen in the last
	// three days. Gone have left.
	Comments, There, NoComment, NoReading, Recent, RecentOpen, Gone int64
}

// readPassEvery is how long after its start a pass is followed by the next,
// when no new day has been counted before.
const readPassEvery = 12 * time.Hour

// OpenReadPass gives the pass under way or, when it is time for one, a new one;
// nil otherwise. With counted, it is time as soon as the keyword discovery has
// counted another day, for which that day's comments waited.
func (s *Store) OpenReadPass(ctx context.Context, now time.Time, counted bool) (*ReadPass, error) {
	var p ReadPass
	var ended *time.Time
	err := s.DB.QueryRow(ctx, `SELECT started_at, after_id, comments, there, no_comment, no_reading, recent, recent_open, gone, ended_at
		FROM analysis.read_comment_passes ORDER BY started_at DESC LIMIT 1`).
		Scan(&p.Started, &p.After, &p.Comments, &p.There, &p.NoComment, &p.NoReading, &p.Recent, &p.RecentOpen, &p.Gone, &ended)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return nil, fmt.Errorf("comments read: %w", err)
	case ended == nil:
		return &p, nil
	default:
		due := !now.Before(p.Started.Add(readPassEvery))
		if counted && !due {
			if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.keyword_discovery_days WHERE counted_at > $1 AND counted_at <= $2)`,
				p.Started, now).Scan(&due); err != nil {
				return nil, fmt.Errorf("comments read: %w", err)
			}
		}
		if !due {
			return nil, nil
		}
	}
	p = ReadPass{Started: now.UTC().Truncate(time.Microsecond)}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.read_comment_passes (started_at) VALUES ($1)`, p.Started); err != nil {
		return nil, fmt.Errorf("comments read: %w", err)
	}
	return &p, nil
}

// SaveReadPass keeps how far a pass has come, and that it has ended.
func (s *Store) SaveReadPass(ctx context.Context, p ReadPass, ended *time.Time) error {
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.read_comment_passes SET after_id = $2, comments = $3, there = $4, no_comment = $5, no_reading = $6,
			recent = $7, recent_open = $8, gone = $9, ended_at = $10 WHERE started_at = $1`,
		p.Started, p.After, p.Comments, p.There, p.NoComment, p.NoReading, p.Recent, p.RecentOpen, p.Gone, ended); err != nil {
		return fmt.Errorf("comments read: %w", err)
	}
	return nil
}

// ReadPassState says when the last whole pass began (the first one, while none
// has ended; zero: there was none), and what share of the comments of the
// three days before it ClickHouse lacked.
func (s *Store) ReadPassState(ctx context.Context) (since time.Time, open float64, err error) {
	var at *time.Time
	if err := s.DB.QueryRow(ctx, `SELECT coalesce(max(started_at) FILTER (WHERE ended_at IS NOT NULL), min(started_at)),
			coalesce((SELECT recent_open::float8 / nullif(recent, 0) FROM analysis.read_comment_passes WHERE ended_at IS NOT NULL
				ORDER BY started_at DESC LIMIT 1), 0) FROM analysis.read_comment_passes`).Scan(&at, &open); err != nil {
		return time.Time{}, 0, fmt.Errorf("comments read: %w", err)
	}
	if at != nil {
		since = *at
	}
	return since, open, nil
}

// readLanguage is the language the AI read in a comment (analysis.analyses a),
// as analysis.language_values name it; NULL when it isn't known.
const readLanguage = `CASE
	WHEN a.lang = 'ar' AND a.dialect IN ('iraqi', 'gulf', 'levantine', 'egyptian', 'msa') THEN a.dialect
	WHEN a.lang = 'ar' AND a.dialect = 'other' THEN 'other_arabic'
	WHEN a.lang = 'other' THEN 'other'
	WHEN a.lang ~ '^[a-z]{2,3}$' THEN a.lang
END`

// What the bot scores take from an item (analysis.content_items c), its
// current reading (analysis.analyses a) and its post (analysis.content_index
// p).
const (
	isFormulaic = `coalesce(a.intent IN ('giveaway_entry', 'greeting_religious', 'tagging'), false)`
	isSpammy    = `coalesce(a.spam OR a.intent = 'spam_ad' OR a.ad_type IS NOT NULL OR 'fraud_scam' = ANY(coalesce(a.legal, '{}')), false)`
	isLong      = `(char_length(c.text) >= 30 AND coalesce(array_length(regexp_split_to_array(btrim(c.text), '\s+'), 1), 0) >= 5)`
	isSentence  = `(char_length(c.text) >= 15)`
	// isQuick: written within a minute of its post.
	isQuick = `(c.created_at - p.created_at BETWEEN interval '0' AND interval '60 seconds')`
)

// The same of a comment that has left (audience_comments.read_flags).
const (
	leftHour      = 31 // the Iraqi hour it was written in
	leftFormulaic = 32
	leftSpammy    = 64
	leftPost      = 128 // its post is known here
	leftQuick     = 256
	leftLong      = 512
	leftSentence  = 1024
	leftLanguage  = 16 // how far its language's code is shifted
)

// leftFlags are those of a comment about to leave; v is its row of
// language_values, zone the parameter with the time zone.
func leftFlags(zone string) string {
	flag := func(is string, bit int) string { return fmt.Sprintf(" + coalesce(%s, false)::int * %d", is, bit) }
	return `(extract(hour FROM c.created_at AT TIME ZONE ` + zone + `)::int` + flag(isFormulaic, leftFormulaic) + flag(isSpammy, leftSpammy) +
		flag(`p.content_id IS NOT NULL`, leftPost) + flag(isQuick, leftQuick) + flag(isLong, leftLong) + flag(isSentence, leftSentence) +
		fmt.Sprintf(` + (coalesce(v.code, CASE WHEN %s IS NULL THEN 0 ELSE 13 END)::int << %d))`, readLanguage, leftLanguage) // 13: other
}

// leftFlag reads one of them (analysis.audience_comments e).
func leftFlag(bit int) string { return fmt.Sprintf(`e.read_flags & %d > 0`, bit) }

// leftDays is for how many days at least it is remembered that a comment that
// has left was read.
const leftDays = 14

// threadKey is a post's 32-bit hash.
func threadKey(id string) string { return `(analysis.text_key(` + id + `) >> 32)::int` }

// LeaveComments takes comments away that ClickHouse was just found to have,
// those that are still as they were then, and says how many.
func (s *Store) LeaveComments(ctx context.Context, cs []ReadComment, now time.Time) (left int64, err error) {
	if len(cs) == 0 {
		return 0, nil
	}
	ids, ats, hashes, versions := make([]string, len(cs)), make([]time.Time, len(cs)), make([][]byte, len(cs)), make([]int32, len(cs))
	for i, c := range cs {
		ids[i], ats[i], hashes[i], versions[i] = c.ID, c.CreatedAt, c.textHash, c.version
	}
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, byIndexOnly); err != nil {
			return err
		}
		// Whoever works on one now keeps it here: it is looked up again.
		rows, err := tx.Query(ctx, `SELECT i.content_id, i.created_at FROM unnest($1::text[], $2::timestamptz[], $3::bytea[], $4::int[]) AS k(id, at, hash, version)
			JOIN analysis.content_index i ON i.content_id = k.id AND i.created_at = k.at AND i.text_hash = k.hash AND i.analysis_version = k.version
			WHERE `+done+` ORDER BY i.content_id FOR UPDATE OF i SKIP LOCKED`, ids, ats, hashes, versions)
		if err != nil {
			return err
		}
		ids, ats = ids[:0:0], ats[:0:0]
		var keys []int64
		var id string
		var at time.Time
		if _, err := pgx.ForEachRow(rows, []any{&id, &at}, func() error {
			ids, ats, keys = append(ids, id), append(ats, at), append(keys, commentKey(id))
			return nil
		}); err != nil || len(ids) == 0 {
			return err
		}
		if err := s.rememberLeft(ctx, tx, ats, ids, keys, now); err != nil {
			return err
		}
		if err := s.addLeft(ctx, tx, ats, ids); err != nil {
			return err
		}
		if err := s.addTopicUses(ctx, tx, ats, ids); err != nil {
			return err
		}
		const of = `unnest($1::timestamptz[], $2::text[]) AS k(at, id)`
		for _, q := range []string{
			`UPDATE analysis.comment_ranks SET was_read = true WHERE content_id = ANY($2::text[]) AND $1::timestamptz[] IS NOT NULL AND NOT was_read`,
			// A deleted one never comes among the top (rankDeleted).
			`INSERT INTO analysis.comment_ranks (content_id, post_id, platform, score, counted_at, was_read)
				SELECT c.content_id, c.thread_id, c.platform, ` + fmt.Sprint(rankDeleted) + `, c.last_seen_at, true
				FROM ` + of + ` JOIN analysis.content_items c ON c.created_at = k.at AND c.content_id = k.id
				WHERE c.status = 'deleted' AND c.thread_id <> ''
				ON CONFLICT (content_id) DO UPDATE SET score = EXCLUDED.score, was_read = true, updated_at = now()`,
			`UPDATE analysis.media_jobs m SET owner_created_at = k.at FROM ` + of + ` WHERE m.owner_content_id = k.id AND m.state <> 'done'`,
			`DELETE FROM analysis.embed_queue WHERE content_id = ANY($2::text[]) AND $1::timestamptz[] IS NOT NULL`,
			`DELETE FROM analysis.replaced_writers x USING ` + of + ` WHERE x.created_at = k.at AND x.content_id = k.id`,
			`DELETE FROM analysis.entity_mentions x USING ` + of + ` WHERE x.created_at = k.at AND x.content_id = k.id`,
			`DELETE FROM analysis.analyses x USING ` + of + ` WHERE x.created_at = k.at AND x.content_id = k.id`,
			`DELETE FROM analysis.content_items x USING ` + of + ` WHERE x.created_at = k.at AND x.content_id = k.id`,
			`DELETE FROM analysis.content_index x USING ` + of + ` WHERE x.created_at = k.at AND x.content_id = k.id`,
		} {
			tag, err := tx.Exec(ctx, q, ats, ids)
			if err != nil {
				return err
			}
			left = tag.RowsAffected() // the last one's
		}
		if left != int64(len(ids)) {
			return fmt.Errorf("%d comments were to leave, %d did", len(ids), left)
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("comments read: %w", err)
	}
	return left, nil
}

// rememberLeft keeps the short memory of comments about to leave.
func (s *Store) rememberLeft(ctx context.Context, tx pgx.Tx, ats []time.Time, ids []string, keys []int64, now time.Time) error {
	keep := max(s.AudienceKeepDays, 1)
	_, err := tx.Exec(ctx, `WITH g AS MATERIALIZED (
			SELECT k.key, analysis.text_key(coalesce(c.text, '')) AS text, `+threadKey(`coalesce(c.thread_id, c.content_id)`)+` AS thread,
				`+leftFlags("$4")+` AS flags
			FROM unnest($1::timestamptz[], $2::text[], $3::bigint[]) AS k(at, id, key)
			JOIN analysis.content_items c ON c.created_at = k.at AND c.content_id = k.id
			LEFT JOIN analysis.analyses a ON a.created_at = k.at AND a.content_id = k.id AND a.is_current
			LEFT JOIN analysis.content_index p ON p.content_id = c.thread_id
			LEFT JOIN analysis.language_values v ON v.value = `+readLanguage+`),
		noted AS (UPDATE analysis.audience_comments e SET read_text = g.text, read_thread = g.thread, read_flags = g.flags
			FROM g WHERE e.comment_key = g.key AND e.day > $6::date RETURNING e.comment_key, e.day)
		INSERT INTO analysis.comments_left (comment_key, text_key, left_on)
		SELECT g.key, g.text, $5::date FROM g WHERE NOT EXISTS (SELECT 1 FROM noted n WHERE n.comment_key = g.key AND n.day >= $7::date)
		ON CONFLICT (comment_key) DO UPDATE SET text_key = EXCLUDED.text_key, left_on = EXCLUDED.left_on`,
		ats, ids, keys, s.Loc.String(), now.In(s.Loc).Format(time.DateOnly),
		// The rows of the last day are about to be rolled up.
		audienceCutoff(now, s.Loc, keep), audienceCutoff(now, s.Loc, keep-leftDays))
	if err != nil {
		return fmt.Errorf("their memory: %w", err)
	}
	return nil
}

// ForgetLeft takes comments out of comments_left that left more than leftDays
// ago, at most n, and says how many.
func (s *Store) ForgetLeft(ctx context.Context, now time.Time, n int) (int64, error) {
	tag, err := s.DB.Exec(ctx, `DELETE FROM analysis.comments_left WHERE comment_key = ANY(ARRAY(
		SELECT comment_key FROM analysis.comments_left WHERE left_on < $1::date LIMIT $2))`, audienceCutoff(now, s.Loc, leftDays), n)
	if err != nil {
		return 0, fmt.Errorf("comments read: %w", err)
	}
	return tag.RowsAffected(), nil
}

// leftUnchanged are the comments among items, none of them here, that were
// read with the text they have now and have left. The text is compared without
// its case and spaces. One read with another text is forgotten: it is read
// again, and is here again with what it says now.
func leftUnchanged(ctx context.Context, tx pgx.Tx, items []*core.Item) (map[string]bool, error) {
	out := map[string]bool{}
	if len(items) == 0 {
		return out, nil
	}
	ids, texts, keys := make([]string, len(items)), make([]string, len(items)), make([]int64, len(items))
	for i, it := range items {
		ids[i], texts[i], keys[i] = it.ContentID, it.Text, commentKey(it.ContentID)
	}
	rows, err := tx.Query(ctx, `SELECT u.id, u.key, coalesce(e.read_text, l.text_key) = analysis.text_key(u.text)
		FROM unnest($1::text[], $2::text[], $3::bigint[]) AS u(id, text, key)
		LEFT JOIN analysis.audience_comments e ON e.comment_key = u.key AND e.read_text IS NOT NULL
		LEFT JOIN analysis.comments_left l ON l.comment_key = u.key
		WHERE e.comment_key IS NOT NULL OR l.comment_key IS NOT NULL ORDER BY u.key`, ids, texts, keys)
	if err != nil {
		return nil, fmt.Errorf("comments that have left: %w", err)
	}
	var id string
	var key int64
	var same bool
	var changed []int64
	var again []string
	if _, err := pgx.ForEachRow(rows, []any{&id, &key, &same}, func() error {
		if same {
			out[id] = true
		} else {
			changed, again = append(changed, key), append(again, id)
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("comments that have left: %w", err)
	}
	if len(changed) == 0 {
		return out, nil
	}
	for _, q := range []string{
		`UPDATE analysis.audience_comments SET read_text = NULL, read_thread = NULL, read_flags = NULL WHERE comment_key = ANY($1)`,
		`DELETE FROM analysis.comments_left WHERE comment_key = ANY($1)`,
	} {
		if _, err := tx.Exec(ctx, q, changed); err != nil {
			return nil, fmt.Errorf("comments that have left: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE analysis.comment_ranks SET was_read = false WHERE content_id = ANY($1) AND was_read`, again); err != nil {
		return nil, fmt.Errorf("comments that have left: %w", err)
	}
	return out, nil
}

// addTopicUses adds the topics comments about to leave carry to their use,
// which decides what joins the list and what rests (Topics, TopicsUse).
func (s *Store) addTopicUses(ctx context.Context, tx pgx.Tx, ats []time.Time, ids []string) error {
	_, err := tx.Exec(ctx, `INSERT INTO analysis.topic_uses_left AS l (topic, day, items)
		SELECT t.topic, (a.analyzed_at AT TIME ZONE $3)::date, count(*)
		FROM unnest($1::timestamptz[], $2::text[]) AS k(at, id)
		JOIN analysis.analyses a ON a.created_at = k.at AND a.content_id = k.id AND a.is_current AND a.taken_from IS NULL
		CROSS JOIN LATERAL unnest(coalesce(a.topics, '{}'::text[])) AS t(topic) WHERE NOT starts_with(t.topic, '@') GROUP BY 1, 2
		ON CONFLICT (topic, day) DO UPDATE SET items = l.items + EXCLUDED.items`, ats, ids, s.Loc.String())
	if err != nil {
		return fmt.Errorf("their topics: %w", err)
	}
	return nil
}

// moveTopicUses gives a topic's use by comments that have left to the one it
// was merged into (nil: it is refused, and nobody needs its use).
func moveTopicUses(ctx context.Context, tx pgx.Tx, id string, into *string) error {
	_, err := tx.Exec(ctx, `WITH d AS (DELETE FROM analysis.topic_uses_left WHERE topic = $1 RETURNING day, items)
		INSERT INTO analysis.topic_uses_left AS l (topic, day, items) SELECT $2, day, items FROM d WHERE $2::text IS NOT NULL
		ON CONFLICT (topic, day) DO UPDATE SET items = l.items + EXCLUDED.items`, id, into)
	return err
}

// platformOf is the platform of an account's ID, as items name it
// (adapter.PlatformName).
func platformOf(id string) string {
	code := `split_part(` + id + `, ':', 1)`
	return `CASE ` + code + ` WHEN 'fb' THEN 'facebook' WHEN 'ig' THEN 'instagram' WHEN 'tt' THEN 'tiktok' WHEN 'yt' THEN 'youtube' ELSE ` + code + ` END`
}
