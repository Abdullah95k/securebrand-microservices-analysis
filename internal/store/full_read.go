package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// Every comment of a chosen set is read (analysis.comments.full; the master,
// 30 December 2026): the comments under an account's posts, or under single
// posts. The set is confidential: nothing here says whom it is for, and no key
// of it goes into a log, an error or a metric.
//
//   - New comments are read as they come, for the plan says so
//     (pipeline.Plan, FullSet).
//   - The older ones that were set aside go on a list (SearchFull, or as they
//     arrive: queueFullWaiting) and from there into the queue, a few thousand
//     at a time (ReadFull), with a place of their own (core.OldFull) that only
//     the set's own money pays (LineFull). Those that wait far back in the
//     queue get that place too.
//   - Once that money is spent or off, those still in the queue go back to
//     where an old one waits (LeaveFull).
//   - Those on the list stay here until they are read or too old (AgeFull),
//     also when what was set aside leaves for ClickHouse (keepWaiting).
//   - Once nothing of a post waits any more, its comments that were drawn for
//     the sample stand for no others: with analysis.comments.full.resend they go
//     out once more as hot (ResendDrawn).
//   - The set's own posts are read anyway; its old ones that still wait far back
//     in the queue are taken along.
//
// With analysis.comments.full.own_pages (Store.FullOwn) the pages that the
// portal's organisations list as their own belong to the set as well, as long
// as they are listed, without a row in full_read_set.

// Kinds of a key of the set.
const (
	FullAccount = "account" // the comments under all of its posts
	FullPost    = "post"
)

// ownPages are the pages the portal's organisations list as their own, as on the
// contract's topics, and since when each is listed.
const ownPages = `(SELECT p.account_id, max(p.added_at) AS added_at FROM analysis.portal_sources p
	JOIN analysis.portal_clients c ON c.client_id = p.client_id AND NOT c.closed
	WHERE p.role = '` + PortalOwn + `' AND p.removed_at IS NULL GROUP BY 1)`

// fullKeys are the keys of the set, the rows of full_read_set and with FullOwn
// those pages.
func (s *Store) fullKeys() string {
	keys := `SELECT key, kind, source_id, added_at FROM analysis.full_read_set`
	if s.FullOwn {
		keys += ` UNION ALL SELECT account_id, '` + FullAccount + `', account_id, added_at FROM ` + ownPages + ` o`
	}
	return `(` + keys + `)`
}

// FullKey is an entry of the set: an account's or a post's ID as on the topics.
type FullKey struct{ Kind, Key string }

// FullChange counts what a change of the set did.
type FullChange struct{ Added, There, Removed, Accounts, Posts int }

// fullLock keeps the jobs on the set to one pod at a time.
const fullLock = `SELECT pg_try_advisory_xact_lock(hashtext('analysis.full_read'))`

// SetFull adds keys to the set, or with replace makes them the whole set. One
// that is in it already stays as it is. Comments waiting for a key that left
// are taken off the list; what was read stays read.
func (s *Store) SetFull(ctx context.Context, keys []FullKey, replace bool) (FullChange, error) {
	var c FullChange
	ids, kinds := make([]string, len(keys)), make([]string, len(keys))
	for i, k := range keys {
		ids[i], kinds[i] = k.Key, k.Kind
	}
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if replace {
			tag, err := tx.Exec(ctx, `DELETE FROM analysis.full_read_set WHERE key <> ALL($1)`, ids)
			if err != nil {
				return err
			}
			c.Removed = int(tag.RowsAffected())
			if _, err := s.leaveWaiting(ctx, tx); err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, `INSERT INTO analysis.full_read_set (key, kind, source_id)
			SELECT DISTINCT ON (k.key) k.key, k.kind, CASE WHEN k.kind = 'account' THEN k.key END
			FROM unnest($1::text[], $2::text[]) AS k(key, kind) ORDER BY k.key ON CONFLICT (key) DO NOTHING`, ids, kinds)
		if err != nil {
			return err
		}
		c.Added = int(tag.RowsAffected())
		return tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE key = ANY($1)), count(*) FILTER (WHERE kind = 'account'), count(*) FILTER (WHERE kind = 'post')
			FROM analysis.full_read_set`, ids).Scan(&c.There, &c.Accounts, &c.Posts)
	})
	c.There -= c.Added
	return c, fullErr("change the set", err)
}

// leaveWaiting takes the comments off the list that no key of the set is for.
// A key that left and comes back is looked through anew.
func (s *Store) leaveWaiting(ctx context.Context, db interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}) (int, error) {
	if _, err := db.Exec(ctx, `DELETE FROM analysis.full_read_from WHERE key NOT IN (SELECT key FROM `+s.fullKeys()+` f)`); err != nil {
		return 0, err
	}
	tag, err := db.Exec(ctx, `WITH k AS MATERIALIZED (SELECT DISTINCT key FROM `+s.fullKeys()+` f)
		DELETE FROM analysis.full_read_waiting w WHERE w.source_id NOT IN (SELECT key FROM k) AND w.post_id NOT IN (SELECT key FROM k)`)
	return int(tag.RowsAffected()), err
}

// LeaveWaiting takes the comments of pages and posts that left the set off the
// list, and says how many: an own page leaves when its organisation no longer
// lists it, or when own_pages goes off.
func (s *Store) LeaveWaiting(ctx context.Context) (int, error) {
	n, err := s.leaveWaiting(ctx, s.DB)
	return n, fullErr("take what left off the list", err)
}

// fullErr says what failed. PostgreSQL names the values of a row in the detail
// of its error, which isn't part of the message.
func fullErr(what string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("comments read in full: %s: %w", what, err)
}

// FullSet gives the set's keys, for the plan of new comments.
func (s *Store) FullSet(ctx context.Context) ([]string, error) {
	rows, err := s.DB.Query(ctx, `SELECT DISTINCT key FROM `+s.fullKeys()+` f`)
	if err != nil {
		return nil, fullErr("the set", err)
	}
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	return keys, fullErr("the set", err)
}

// FullSource is an account with comments of the set: all of them, or those
// under some of its posts.
type FullSource struct {
	ID    string
	Whole bool
	Posts []string
	// At is when the last of its keys was added.
	At time.Time
}

// keys are its keys in the set.
func (f FullSource) keys() []string {
	if f.Whole {
		return append([]string{f.ID}, f.Posts...)
	}
	return f.Posts
}

// FullSources gives the accounts to look for the set's comments under. A post
// is looked up once it is here; unknown counts those that aren't.
func (s *Store) FullSources(ctx context.Context) (sources []FullSource, unknown int, err error) {
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.full_read_set f SET source_id = c.source_id
		FROM analysis.content_index i JOIN analysis.content_items c ON c.created_at = i.created_at AND c.content_id = i.content_id
		WHERE f.source_id IS NULL AND i.content_id = f.key`); err != nil {
		return nil, 0, fullErr("the posts' accounts", err)
	}
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.full_read_set WHERE source_id IS NULL`).Scan(&unknown); err != nil {
		return nil, 0, fullErr("the accounts", err)
	}
	rows, err := s.DB.Query(ctx, `SELECT source_id, bool_or(kind = 'account'), coalesce(array_agg(key) FILTER (WHERE kind = 'post'), '{}'), max(added_at)
		FROM `+s.fullKeys()+` f WHERE source_id IS NOT NULL GROUP BY 1 ORDER BY 1`)
	if err != nil {
		return nil, 0, fullErr("the accounts", err)
	}
	sources, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (FullSource, error) {
		var f FullSource
		return f, r.Scan(&f.ID, &f.Whole, &f.Posts, &f.At)
	})
	return sources, unknown, fullErr("the accounts", err)
}

// queueFullWaiting puts a comment of the set that is held on its list.
func queueFullWaiting(b *pgx.Batch, it *core.Item) {
	b.Queue(`INSERT INTO analysis.full_read_waiting (content_id, source_id, post_id, created_at) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`,
		it.ContentID, it.SourceID, it.ThreadID, it.CreatedAt)
}

// fullHeld are the held comments of a FullSource ($1 its ID, $2 since when, $3
// whole, $4 its posts) that nobody has read and that have a text.
const fullHeld = `analysis.comment_holds h WHERE h.source_id = $1 AND h.created_at >= $2 AND ($3 OR h.post_id = ANY($4))
	AND h.read_at IS NULL AND h.status = 'visible' AND btrim(coalesce(h.item->>'Text', '')) <> ''`

// FullSearch is what a look for one account's comments found.
type FullSearch struct {
	Done                 bool // false: another pod is at the set
	Aside, Moved, Raised int
}

// SearchFull looks for the comments of a source published since then that
// nobody has read. Those set aside go on the list. Those of the sample that
// wait in the queue go to the other comments of the set: a new one before the
// sample, as if it came now, and with pays (the set's own money pays now) an
// old one to its own place, old posts with them.
func (s *Store) SearchFull(ctx context.Context, f FullSource, since time.Time, pays bool) (FullSearch, error) {
	var r FullSearch
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, fullLock).Scan(&r.Done); err != nil || !r.Done {
			return err
		}
		if err := holdsByIndex(ctx, tx); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO analysis.full_read_waiting (content_id, source_id, post_id, created_at)
			SELECT h.content_id, h.source_id, h.post_id, h.created_at FROM `+fullHeld+` ON CONFLICT DO NOTHING`, f.ID, since, f.Whole, f.Posts)
		if err != nil {
			return err
		}
		r.Aside = int(tag.RowsAffected())
		if err := s.fullFrom(ctx, tx, f, since); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `WITH c AS MATERIALIZED (
				SELECT c.content_id FROM analysis.content_items c
				JOIN analysis.content_index i ON i.content_id = c.content_id AND i.state = 'queued'
				WHERE c.source_id = $1 AND c.created_at >= $2 AND ($3 OR c.thread_id = ANY($4) OR c.content_id = ANY($4))),
			k AS (
				SELECT q.content_id, q.route FROM c JOIN analysis.analysis_queue q ON q.content_id = c.content_id
				WHERE q.route = ANY(`+postRoutes+`) AND q.lane = $5 AND q.request_id IS NULL
				  AND (q.priority = $6 OR $9 AND q.priority = $7 AND q.old_order <> $8)
				FOR UPDATE OF q SKIP LOCKED),
			u AS (
				UPDATE analysis.analysis_queue q SET
					old_order = CASE WHEN q.priority = $7 THEN $8 ELSE q.old_order END,
					priority = CASE WHEN q.priority = $6 THEN $10 ELSE q.priority END
				FROM k WHERE q.content_id = k.content_id AND q.route = k.route
				RETURNING q.priority)
			SELECT count(*) FILTER (WHERE priority = $7), count(*) FILTER (WHERE priority <> $7) FROM u`,
			f.ID, since, f.Whole, f.Posts, core.LaneBatch, core.PriorityBackground, core.PriorityHistory, core.OldFull,
			pays, core.PriorityNormal).Scan(&r.Moved, &r.Raised)
	})
	return r, fullErr("look for comments", err)
}

// fullFrom notes at the first look for a source's comments since when all of them
// are here or were read: from as far back as the set is read when its key was
// added, but none that were set aside in a piece that has gone to ClickHouse
// since. Those held that are older than since are never read: their posts have a
// gap until then.
func (s *Store) fullFrom(ctx context.Context, tx pgx.Tx, f FullSource, since time.Time) error {
	if _, err := tx.Exec(ctx, `INSERT INTO analysis.full_read_from (key, since)
		SELECT key, greatest(min(added_at) - (now() - $2::timestamptz),
			(SELECT max(piece) + make_interval(secs => $3) FROM analysis.comment_hold_pieces WHERE detached_at IS NOT NULL OR dropped_at IS NOT NULL))
		FROM `+s.fullKeys()+` k WHERE key = ANY($1) GROUP BY key ON CONFLICT (key) DO NOTHING`, f.keys(), since, holdPiece.Seconds()); err != nil {
		return err
	}
	var from *time.Time
	if err := tx.QueryRow(ctx, `SELECT min(since) FROM analysis.full_read_from WHERE key = ANY($1)`, f.keys()).Scan(&from); err != nil || from == nil || !from.Before(since) {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO analysis.full_read_gaps AS g (post_id, until)
		SELECT h.post_id, max(h.created_at) FROM `+fullHeld+` AND h.created_at < $5 AND h.post_id IS NOT NULL GROUP BY 1
		ON CONFLICT (post_id) DO UPDATE SET until = greatest(g.until, EXCLUDED.until)`, f.ID, *from, f.Whole, f.Posts, since)
	return err
}

// AgeFull takes the comments published before since off the list, unread, and
// says how many. Their posts have a gap until then.
func (s *Store) AgeFull(ctx context.Context, since time.Time) (int, error) {
	var n int
	err := s.DB.QueryRow(ctx, `WITH d AS (DELETE FROM analysis.full_read_waiting WHERE created_at < $1 RETURNING post_id, created_at),
		i AS (INSERT INTO analysis.full_read_gaps AS g (post_id, until) SELECT post_id, max(created_at) FROM d GROUP BY 1
			ON CONFLICT (post_id) DO UPDATE SET until = greatest(g.until, EXCLUDED.until))
		SELECT count(*) FROM d`, since).Scan(&n)
	return n, fullErr("take the too old ones off the list", err)
}

// fullDrawn are the comments of a source ($1 its ID, $2 its keys) that were read
// as part of the sample while all of their post's were known here, and whether
// they stand for no others any more (alone): nothing of the post waits, neither
// set aside nor far back in the queue, and none as old stayed unread.
const fullDrawn = `WITH w AS MATERIALIZED (SELECT key, since FROM analysis.full_read_from WHERE key = ANY($2)),
	d AS MATERIALIZED (
		SELECT c.created_at, c.content_id, c.thread_id, s.since FROM analysis.content_items c
		CROSS JOIN LATERAL (SELECT min(w.since) AS since FROM w WHERE w.key IN (c.source_id, c.thread_id)) s
		WHERE c.source_id = $1 AND c.created_at >= (SELECT min(since) FROM w) AND c.created_at >= s.since
		  AND c.kind <> 'post' AND c.thread_id IS NOT NULL AND c.read_reason = 'sample'
		  AND (SELECT i.state FROM analysis.content_index i WHERE i.content_id = c.content_id) = 'analyzed'),
	p AS MATERIALIZED (
		SELECT p.ids, p.ats, coalesce((SELECT g.until FROM analysis.full_read_gaps g WHERE g.post_id = p.thread_id), '-infinity') AS gap,
			coalesce((SELECT true FROM analysis.full_read_waiting a WHERE a.post_id = p.thread_id AND a.created_at >= p.since LIMIT 1),
				(SELECT true FROM analysis.analysis_queue q WHERE q.thread_id = p.thread_id AND q.priority = 3 AND q.content_id <> q.thread_id
					AND q.created_at >= p.since LIMIT 1), false) AS waits
		FROM (SELECT thread_id, since, array_agg(content_id) AS ids, array_agg(created_at) AS ats FROM d GROUP BY 1, 2) p)
	SELECT u.id, NOT p.waits AND u.at > p.gap AS alone FROM p CROSS JOIN LATERAL unnest(p.ids, p.ats) u(id, at)`

// drawnAlone gives the comments of fullDrawn that stand for no others, and how
// many there are in all.
func (s *Store) drawnAlone(ctx context.Context, f FullSource) (ids []string, all int, err error) {
	rows, err := s.DB.Query(ctx, fullDrawn, f.ID, f.keys())
	if err != nil {
		return nil, 0, err
	}
	var id string
	var alone bool
	_, err = pgx.ForEachRow(rows, []any{&id, &alone}, func() error {
		if all++; alone {
			ids = append(ids, id)
		}
		return nil
	})
	return ids, all, err
}

// CountDrawn counts a source's comments that were read as part of the sample,
// and those of them that ResendDrawn would send again. Read-only.
func (s *Store) CountDrawn(ctx context.Context, f FullSource) (all, alone int, err error) {
	ids, all, err := s.drawnAlone(ctx, f)
	return all, len(ids), fullErr("count the drawn ones", err)
}

// ResendDrawn gives the comments of a source that were drawn for the sample, and
// whose post has been read in full since, the reason hot and publishes their
// results once more with it, under a higher version and without an AI call: who
// scales the sample to all comments would count each of them for ten, beside the
// others that were read.
func (s *Store) ResendDrawn(ctx context.Context, f FullSource) (sent int, err error) {
	ids, _, err := s.drawnAlone(ctx, f)
	if err != nil {
		return 0, fullErr("the drawn ones", err)
	}
	for some := range slices.Chunk(ids, resendAtOnce) {
		start := time.Now()
		var n int
		if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
			n, err = resendAs(ctx, tx, some, core.ReadHot)
			return err
		}); err != nil {
			return sent, fullErr("send the drawn ones again", err)
		}
		sent += n
		select {
		case <-ctx.Done():
			return sent, nil
		case <-time.After(time.Since(start)): // half of the time belongs to the others
		}
	}
	return sent, nil
}

// fullQueueMost is how many of the set's old comments wait in the queue at
// once: more than a round sends, and few enough to change one's mind about.
const fullQueueMost = 10000

// fullPosts is how many of the newest comments on the list say whose turn it
// is: their posts' other comments come with them, so the requests are full.
const fullPosts = 200

// ReadFull puts up to most comments of the list in the queue (through Ingest,
// with plan), while fewer than fullQueueMost wait there: the posts with the
// newest comment first, each with all of its comments. more is false when there
// is nothing more to do now.
func (s *Store) ReadFull(ctx context.Context, most int, plan Planner) (read int, more bool, err error) {
	full := func(it *core.Item) Plan {
		pl := plan(it)
		if pl.Read == "" {
			pl.Read = core.ReadHot
		}
		pl.Lane, pl.Priority, pl.Place = core.LaneBatch, core.PriorityHistory, core.OldFull
		return pl
	}
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var ok bool
		if err := tx.QueryRow(ctx, fullLock).Scan(&ok); err != nil || !ok {
			return err
		}
		if err := holdsByIndex(ctx, tx); err != nil {
			return err
		}
		var room int
		if err := tx.QueryRow(ctx, `SELECT $1 - count(*) FROM (SELECT 1 FROM analysis.analysis_queue
			WHERE lane = 'batch' AND priority = 3 AND route = $2 AND old_order = $3 AND request_id IS NULL LIMIT $1) q`,
			fullQueueMost, core.RouteComment, core.OldFull).Scan(&room); err != nil || room <= 0 {
			return err
		}
		most = min(most, room)
		rows, err := tx.Query(ctx, `WITH p AS (
				SELECT post_id, max(created_at) AS newest FROM (
					SELECT post_id, created_at FROM analysis.full_read_waiting ORDER BY created_at DESC LIMIT $2) n GROUP BY 1)
			SELECT w.content_id FROM p JOIN analysis.full_read_waiting w USING (post_id)
			ORDER BY p.newest DESC, p.post_id, w.created_at DESC, w.content_id LIMIT $1`, most, fullPosts)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || len(ids) == 0 {
			return err
		}
		rows, err = tx.Query(ctx, `SELECT `+heldItem+` FROM analysis.comment_holds h
			WHERE h.content_id = ANY($1) AND h.status = 'visible' AND h.read_at IS NULL`, ids)
		if err != nil {
			return err
		}
		recs, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
		if err != nil {
			return err
		}
		items := make([]*core.Item, len(recs))
		for i, rec := range recs {
			if items[i], err = readHold(rec); err != nil {
				return errors.New("a held comment can't be read") // never its text
			}
			items[i].ReadAs = core.ReadHot
		}
		for _, group := range groupByPlatform(items) {
			st, err := s.Ingest(ctx, group, full)
			if err != nil {
				return err // still on the list; what is stored isn't read twice
			}
			read += st.New
		}
		// Queued now, or read or deleted meanwhile.
		_, err = tx.Exec(ctx, `DELETE FROM analysis.full_read_waiting WHERE content_id = ANY($1)`, ids)
		more = err == nil
		return err
	})
	return read, more, fullErr("read what was set aside", err)
}

// LeaveFull gives up to limit of the set's old items in the queue back the
// place an old one has: the set's own money pays for them no longer.
func (s *Store) LeaveFull(ctx context.Context, limit int) (int, error) {
	var ids []string
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT content_id FROM analysis.analysis_queue
			WHERE lane = 'batch' AND priority = 3 AND route = ANY(`+postRoutes+`) AND old_order = $1 AND request_id IS NULL
			LIMIT $2 FOR UPDATE SKIP LOCKED`, core.OldFull, limit)
		if err != nil {
			return err
		}
		if ids, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil || len(ids) == 0 {
			return err
		}
		order := make([]int, len(ids))
		for i, id := range ids {
			order[i] = core.OldOrder(id, s.commentShare())
		}
		_, err = tx.Exec(ctx, `UPDATE analysis.analysis_queue q SET old_order = v.n FROM unnest($1::text[], $2::int[]) AS v(id, n)
			WHERE q.content_id = v.id AND q.old_order = $3`, ids, order, core.OldFull)
		return err
	})
	return len(ids), fullErr("give back their place", err)
}

// ForgetFull empties the list (not the set), with what was noted of the accounts
// looked through, and gives those in the queue their place back: for a start with
// the reading off.
func (s *Store) ForgetFull(ctx context.Context) error {
	for _, table := range []string{"full_read_waiting", "full_read_from", "full_read_gaps"} {
		if _, err := s.DB.Exec(ctx, `DELETE FROM analysis.`+table); err != nil {
			return fullErr("empty the list", err)
		}
	}
	for {
		if n, err := s.LeaveFull(ctx, fullQueueMost); err != nil || n < fullQueueMost {
			return err
		}
	}
}

// FullWaiting counts what waits for the set's own money: comments on the list,
// and comments and old posts in the queue.
func (s *Store) FullWaiting(ctx context.Context) (aside, queued int64, err error) {
	err = s.DB.QueryRow(ctx, `SELECT (SELECT count(*) FROM analysis.full_read_waiting),
		(SELECT count(*) FROM analysis.analysis_queue WHERE lane = 'batch' AND priority = 3 AND route = ANY(`+postRoutes+`) AND old_order = $1 AND request_id IS NULL)`,
		core.OldFull).Scan(&aside, &queued)
	return aside, queued, fullErr("count what waits", err)
}

// FullCount is a platform's comments of the set, published since a day.
type FullCount struct {
	// Read, and Queued to be read anyway (new ones, from the day's budget).
	Read, Queued int64
	// Aside were set aside unread; Behind wait far back in the queue. Both are
	// what the set's own money pays: Requests, at least, over Posts posts.
	Aside, Behind, Posts, Requests int64
	// OldPosts are the set's own posts that wait far back in the queue, which
	// its money pays as well.
	OldPosts int64
	// Day are the new comments of the last 24 hours that were set aside, which
	// the day's budget pays from now on, and DayRequests their requests, at
	// least.
	Day, DayRequests int64
}

// Add adds another count to this one.
func (c *FullCount) Add(o FullCount) {
	c.Read, c.Queued, c.Aside, c.Behind = c.Read+o.Read, c.Queued+o.Queued, c.Aside+o.Aside, c.Behind+o.Behind
	c.Posts, c.Requests, c.OldPosts = c.Posts+o.Posts, c.Requests+o.Requests, c.OldPosts+o.OldPosts
	c.Day, c.DayRequests = c.Day+o.Day, c.DayRequests+o.DayRequests
}

// FullPacking is how comments go into requests: at most Items and Chars
// characters of a post in one.
type FullPacking struct{ Items, Chars int }

// CountFull counts the comments of a source published since then, by platform,
// into out. Comments published historyAfter before they came aren't new.
// Read-only.
func (s *Store) CountFull(ctx context.Context, f FullSource, since time.Time, historyAfter time.Duration, pack FullPacking, out map[string]*FullCount) error {
	rows, err := s.DB.Query(ctx, `WITH a AS (
			SELECT h.platform, h.post_id, char_length(h.item->>'Text') AS chars, 'aside' AS state,
				h.held_at >= now() - interval '24 hours' AND h.created_at >= h.held_at - make_interval(secs => $5) AS day
			FROM `+fullHeld+`
			UNION ALL
			SELECT c.platform, coalesce(c.thread_id, c.content_id), char_length(c.text), CASE WHEN c.kind = 'post' THEN
					CASE WHEN i.state = 'queued' AND q.priority = 3 THEN 'post' END
				WHEN i.state = 'analyzed' THEN 'read'
				WHEN i.state = 'queued' AND q.priority = 3 THEN 'behind' WHEN i.state = 'queued' THEN 'queued' END, false
			FROM analysis.content_items c JOIN analysis.content_index i ON i.content_id = c.content_id
			LEFT JOIN analysis.analysis_queue q ON q.content_id = c.content_id AND q.route = ANY(`+postRoutes+`)
			WHERE c.source_id = $1 AND c.created_at >= $2 AND ($3 OR c.thread_id = ANY($4) OR c.content_id = ANY($4)) AND i.visible),
		p AS (
			SELECT platform, post_id, count(*) FILTER (WHERE state = 'read') AS read, count(*) FILTER (WHERE state = 'queued') AS queued,
				count(*) FILTER (WHERE state = 'post') AS posts, count(*) FILTER (WHERE state = 'aside') AS aside, count(*) FILTER (WHERE state = 'behind') AS behind,
				coalesce(sum(chars) FILTER (WHERE state IN ('aside', 'behind')), 0) AS chars,
				count(*) FILTER (WHERE day) AS day, coalesce(sum(chars) FILTER (WHERE day), 0) AS day_chars
			FROM a GROUP BY 1, 2)
		SELECT platform, sum(read)::bigint, sum(queued)::bigint, sum(aside)::bigint, sum(behind)::bigint, count(*) FILTER (WHERE aside + behind > 0),
			sum(greatest(ceil((aside + behind) / $6::numeric), ceil(chars / $7::numeric)))::bigint, sum(posts)::bigint,
			sum(day)::bigint, sum(greatest(ceil(day / $6::numeric), ceil(day_chars / $7::numeric)))::bigint
		FROM p GROUP BY 1`, f.ID, since, f.Whole, f.Posts, historyAfter.Seconds(), max(pack.Items, 1), max(pack.Chars, 1))
	if err != nil {
		return fullErr("count", err)
	}
	var platform string
	var c FullCount
	_, err = pgx.ForEachRow(rows, []any{&platform, &c.Read, &c.Queued, &c.Aside, &c.Behind, &c.Posts, &c.Requests, &c.OldPosts, &c.Day, &c.DayRequests}, func() error {
		if out[platform] == nil {
			out[platform] = &FullCount{}
		}
		out[platform].Add(c)
		return nil
	})
	return fullErr("count", err)
}
