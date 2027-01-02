package store

import (
	"context"
	"errors"
	"fmt"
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
func (s *Store) leaveWaiting(ctx context.Context, db interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}) (int, error) {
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

// fullQueueMost is how many of the set's old comments wait in the queue at
// once: more than a round sends, and few enough to change one's mind about.
const fullQueueMost = 10000

// fullPosts is how many of the newest comments on the list say whose turn it
// is: their posts' other comments come with them, so the requests are full.
const fullPosts = 200

// ReadFull puts up to most comments of the list in the queue (through Ingest,
// with plan), while fewer than fullQueueMost wait there: the posts with the
// newest comment first, each with all of its comments. Those published before
// since leave the list unread. more is false when there is nothing more to do
// now.
func (s *Store) ReadFull(ctx context.Context, since time.Time, most int, plan Planner) (read int, more bool, err error) {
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
		if _, err := tx.Exec(ctx, `DELETE FROM analysis.full_read_waiting WHERE created_at < $1`, since); err != nil {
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

// ForgetFull empties the list (not the set) and gives those in the queue their
// place back: for a start with the reading off.
func (s *Store) ForgetFull(ctx context.Context) error {
	if _, err := s.DB.Exec(ctx, `DELETE FROM analysis.full_read_waiting`); err != nil {
		return fullErr("empty the list", err)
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
