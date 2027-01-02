package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// PostWait says what happens to a post whose pictures and videos weren't
// read yet when its turn comes (analysis.media_context). The zero value: it is
// read without them, and never again for them.
type PostWait struct {
	// For is how long a new post waits for its files to be read. One that
	// names none waits First for a file to be announced, and For once one was.
	For, First time.Duration
	// Late is for how long after its reading a post that was read without
	// them, or that has no text of its own, is looked at again.
	Late time.Duration
	// Again: one read without them is read once more when they come.
	// NoText: one without text of its own is read once they were.
	Again, NoText bool
	// Little: of those read without them, one with fewer letters of its own
	// (textnorm.OwnLetters) is read once more before the others.
	Little int
}

// The kinds of analysis.media_waits (migration 00092).
const (
	waitFirst  = "first"
	waitNoText = "no_text"
	waitLate   = "late"
	waitAgain  = "again"
)

// ReasonMedia is the queue reason of a post read for its pictures and videos:
// once more, or for the first time because it has no text of its own.
const ReasonMedia = "media"

// waitsForMedia reports whether a new post waits for its files before it is
// read.
func (s *Store) waitsForMedia(it *core.Item, p Plan) bool {
	return s.PostWait.For > 0 && waitsInBatch(it, p)
}

// waitsInBatch reports whether a post may wait for the rest of it before it is
// read: on the batch lane alone, and not as history, whose files mostly go
// unread. The posts of hot and clients' accounts don't wait, nor do those that
// name a client's brand (Plan.NoWait).
func waitsInBatch(it *core.Item, p Plan) bool {
	return it.Kind == core.KindPost && p.Lane == core.LaneBatch && p.Priority == core.PriorityNormal && !p.NoWait
}

// queueMediaWait notes that a post waits for its pictures and videos, before
// its queue entry is written (mediaUntilSQL reads it). An edit keeps the wait
// it is in, unless it names a client's brand now.
func (s *Store) queueMediaWait(b *pgx.Batch, it *core.Item, p Plan, analyzable, seen bool) {
	if it.Kind != core.KindPost || p.Priority == core.PriorityHistory {
		return
	}
	w := s.PostWait
	add := func(kind string, wait time.Duration) {
		b.Queue(`INSERT INTO analysis.media_waits (content_id, created_at, platform, kind, files, until)
			VALUES ($1, $2, $3, $4, $5, now() + make_interval(secs => $6))
			ON CONFLICT (content_id) DO UPDATE SET kind = EXCLUDED.kind, files = EXCLUDED.files, since = now(), until = EXCLUDED.until`,
			it.ContentID, it.CreatedAt, it.Platform, kind, len(it.MediaIDs), wait.Seconds())
	}
	switch {
	case !analyzable && w.NoText:
		add(waitNoText, w.Late)
	case !analyzable:
	case seen && p.NoWait:
		b.Queue(`DELETE FROM analysis.media_waits WHERE content_id = $1 AND kind IN ($2, $3)`, it.ContentID, waitFirst, waitNoText)
	case seen && (w.For > 0 || w.NoText):
		// It got its text: from now on it waits as one with text does, from
		// when it first came.
		b.Queue(`UPDATE analysis.media_waits SET files = $2, kind = $3,
			until = CASE WHEN kind = $4 THEN least(until, greatest(now(), since + make_interval(secs => $5))) ELSE until END
			WHERE content_id = $1 AND kind IN ($3, $4)`,
			it.ContentID, len(it.MediaIDs), waitFirst, waitNoText, w.For.Seconds())
	case s.waitsForMedia(it, p) && !seen:
		wait := w.For
		if len(it.MediaIDs) == 0 {
			wait = min(w.First, w.For)
		}
		add(waitFirst, wait)
	}
}

// mediaUntilSQL is until when the post $1 waits for its files (NULL: it
// doesn't).
const mediaUntilSQL = `(SELECT w.until FROM analysis.media_waits w WHERE w.content_id = $1 AND w.kind = '` + waitFirst + `')`

// postFilesSQL counts the files announced for the post w.content_id: known, and
// of them those that aren't a video's still picture (named), those still to be
// read (open), those read, and when the last came.
const postFilesSQL = `CROSS JOIN LATERAL (
		SELECT count(*) AS known, count(*) FILTER (WHERE coalesce(role, '') NOT IN ('cover', 'thumbnail')) AS named,
			count(*) FILTER (WHERE state = 'pending') AS open, count(*) FILTER (WHERE state = 'done') AS read, max(received_at) AS last
		FROM analysis.media_jobs WHERE owner_content_id = w.content_id) f`

// filesInSQL: every file the post names was announced and none is still to be
// read. One that was never announced is waited for no longer than $1 seconds
// after the last that was.
const filesInSQL = `f.known > 0 AND f.open = 0 AND (w.files > 0 AND f.named >= w.files OR f.last < now() - make_interval(secs => $1))`

// PlatformCount counts posts by platform and what became of them.
type PlatformCount struct {
	Platform, What string
	N              int64
}

// EndMediaWaits lets the posts go whose pictures and videos are in, or that
// waited long enough, and reports them: "ready" (at least one was read),
// "unread" (all are dealt with, none could be read), "missing" (too long:
// files it has aren't read yet) and "none" (it has none).
func (s *Store) EndMediaWaits(ctx context.Context) ([]PlatformCount, error) {
	var out []PlatformCount
	_, err := s.alone(ctx, "analysis.media_waits", func() error {
		rows, err := s.DB.Query(ctx, `
			WITH a AS MATERIALIZED (
				SELECT w.content_id, w.platform, w.since + make_interval(secs => $2) AS longest,
					CASE WHEN `+filesInSQL+` THEN CASE WHEN f.read > 0 THEN 'ready' ELSE 'unread' END
						WHEN f.known > 0 AND w.until < w.since + make_interval(secs => $2) AND w.since + make_interval(secs => $2) > now() THEN 'longer'
						WHEN w.until <= now() THEN CASE WHEN f.known > 0 OR w.files > 0 THEN 'missing' ELSE 'none' END END AS what
				FROM analysis.media_waits w `+postFilesSQL+`
				WHERE w.kind = '`+waitFirst+`'),
			e AS MATERIALIZED ( -- only these are locked: most still wait
				SELECT a.* FROM a JOIN analysis.media_waits m ON m.content_id = a.content_id
				WHERE a.what IS NOT NULL AND m.kind = '`+waitFirst+`' FOR UPDATE OF m SKIP LOCKED),
			q AS MATERIALIZED (
				SELECT q.content_id, q.route, e.what, e.longest FROM analysis.analysis_queue q JOIN e ON e.content_id = q.content_id
				WHERE q.attempts = 0 AND q.last_error IS NULL AND q.lease_until IS NULL
				FOR UPDATE OF q SKIP LOCKED),
			u AS (
				UPDATE analysis.analysis_queue a SET not_before = CASE q.what WHEN 'longer' THEN q.longest ELSE now() END
				FROM q WHERE a.content_id = q.content_id AND a.route = q.route),
			l AS (
				UPDATE analysis.media_waits m SET until = e.longest FROM e WHERE m.content_id = e.content_id AND e.what = 'longer'),
			d AS (
				DELETE FROM analysis.media_waits m USING e WHERE m.content_id = e.content_id AND e.what <> 'longer')
			SELECT platform, what, count(*) FROM e WHERE what <> 'longer' GROUP BY 1, 2`,
			s.PostWait.First.Seconds(), s.PostWait.For.Seconds())
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, pgx.RowToStructByPos[PlatformCount])
		return err
	})
	return out, err
}

// LateMedia is a post that was read without its pictures and videos, or not
// at all as it has no text, and whose files have been read since.
type LateMedia struct {
	Item core.Item
	// Read is its reading; nil: none yet.
	Read *core.Result
	// Files is what was read in each of its files.
	Files []core.MediaResult
}

// MediaCame returns up to limit such posts: those without text (Read is nil),
// or those read without their files. Those with little text first, then the
// last read: a day allows only so many, and what is left over should be what
// matters least.
func (s *Store) MediaCame(ctx context.Context, noText bool, limit int) ([]LateMedia, error) {
	kind := waitLate
	if noText {
		kind = waitNoText
	}
	rows, err := s.DB.Query(ctx, `SELECT w.created_at, w.content_id FROM analysis.media_waits w `+postFilesSQL+`
		WHERE w.kind = $2 AND w.until > now() AND f.read > 0 AND `+filesInSQL+`
		ORDER BY w.little DESC, w.since DESC, w.content_id LIMIT $3`, s.PostWait.First.Seconds(), kind, limit)
	if err != nil {
		return nil, err
	}
	var ats []time.Time
	var ids []string
	var at time.Time
	var id string
	if _, err := pgx.ForEachRow(rows, []any{&at, &id}, func() error {
		ats, ids = append(ats, at), append(ids, id)
		return nil
	}); err != nil || len(ids) == 0 {
		return nil, err
	}
	items, err := s.LoadItems(ctx, ats, ids)
	if err != nil {
		return nil, err
	}
	late := make(map[string]*LateMedia, len(items))
	for id, it := range items {
		if it.Status == "" || it.Status == core.StatusVisible {
			late[id] = &LateMedia{Item: it}
		}
	}
	var raw []byte
	rows, err = s.DB.Query(ctx, `SELECT content_id, result FROM analysis.analyses
		WHERE created_at = ANY($1) AND content_id = ANY($2) AND is_current`, ats, ids)
	if err != nil {
		return nil, err
	}
	if _, err := pgx.ForEachRow(rows, []any{&id, &raw}, func() error {
		if l := late[id]; l != nil {
			l.Read = &core.Result{}
			return json.Unmarshal(raw, l.Read)
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("readings: %w", err)
	}
	rows, err = s.DB.Query(ctx, `SELECT owner_content_id, result FROM analysis.media_analyses WHERE owner_content_id = ANY($1)
		ORDER BY owner_content_id, media_id`, ids)
	if err != nil {
		return nil, err
	}
	if _, err := pgx.ForEachRow(rows, []any{&id, &raw}, func() error {
		if l := late[id]; l != nil {
			var m core.MediaResult
			if err := json.Unmarshal(raw, &m); err != nil {
				return err
			}
			l.Files = append(l.Files, m)
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("files: %w", err)
	}
	out := make([]LateMedia, 0, len(late))
	var gone []string
	for _, id := range ids {
		if l := late[id]; l != nil && len(l.Files) > 0 {
			out = append(out, *l)
		} else {
			gone = append(gone, id) // deleted since, or its files' readings were
		}
	}
	return out, s.DropMediaWaits(ctx, gone)
}

// DropMediaWaits ends the waits of posts that aren't to be read again.
func (s *Store) DropMediaWaits(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := s.DB.Exec(ctx, `DELETE FROM analysis.media_waits WHERE content_id = ANY($1) AND kind IN ($2, $3)`, ids, waitLate, waitNoText)
	return err
}

// ReadForMedia queues a post to be read with its pictures and videos, as p
// says: once more, or for the first time when it has no text of its own. It
// reports false when its wait ended meanwhile, or while it is being read: that
// reading may have begun without them, so it is asked about again.
func (s *Store) ReadForMedia(ctx context.Context, l *LateMedia, p Plan) (bool, error) {
	ok := false
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		it := &l.Item
		// Under the lock an edit or another reading of it takes first.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM analysis.content_index WHERE content_id = $1 FOR UPDATE`, it.ContentID); err != nil {
			return err
		}
		var queued bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.analysis_queue WHERE content_id = $1 AND route = ANY(`+postRoutes+`))`,
			it.ContentID).Scan(&queued); err != nil || queued {
			return err
		}
		write := `UPDATE analysis.media_waits SET kind = '` + waitAgain + `', since = now(), until = now() + make_interval(secs => $2)
			WHERE content_id = $1 AND kind = '` + waitLate + `'`
		args := []any{it.ContentID, s.PostWait.Late.Seconds()}
		if l.Read == nil {
			write, args = `DELETE FROM analysis.media_waits WHERE content_id = $1 AND kind IN ('`+waitLate+`', '`+waitNoText+`')`, args[:1]
		}
		tag, err := tx.Exec(ctx, write, args...)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if l.Read == nil {
			if _, err := tx.Exec(ctx, `UPDATE analysis.content_items SET skip_reason = NULL WHERE created_at = $1 AND content_id = $2`,
				it.CreatedAt, it.ContentID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE analysis.content_index SET state = 'queued', updated_at = now()
				WHERE content_id = $1 AND state = 'skipped'`, it.ContentID); err != nil {
				return err
			}
		}
		tag, err = tx.Exec(ctx, `INSERT INTO analysis.analysis_queue (content_id, route, created_at, thread_id, source_id, lane, priority, reason)
			VALUES ($1, $2, $3, NULLIF($4, ''), $5, $6, $7, $8) ON CONFLICT (content_id, route) DO NOTHING`,
			it.ContentID, p.Route, it.CreatedAt, it.ThreadID, QueueSource(*it, p.Route), p.Lane, p.Priority, ReasonMedia)
		ok = err == nil && tag.RowsAffected() > 0
		return err
	})
	return ok, err
}

// ReadAgainSince counts the posts queued since t to be read once more.
func (s *Store) ReadAgainSince(ctx context.Context, t time.Time) (n int, err error) {
	err = s.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.media_waits WHERE kind = $1 AND since >= $2`, waitAgain, t).Scan(&n)
	return n, err
}

// ExpireMediaWaits forgets the posts whose pictures and videos didn't come in
// time, and reports them: "no_text" (never read), "late" (not read again) and
// "no_files" (read, and none was ever announced).
func (s *Store) ExpireMediaWaits(ctx context.Context) ([]PlatformCount, error) {
	rows, err := s.DB.Query(ctx, `WITH d AS (
			DELETE FROM analysis.media_waits WHERE kind <> $1 AND until <= now() RETURNING content_id, platform, kind, files)
		SELECT platform, CASE WHEN kind = $3 AND files = 0 AND NOT EXISTS (
			SELECT 1 FROM analysis.media_jobs m WHERE m.owner_content_id = d.content_id) THEN 'no_files' ELSE kind END, count(*)
		FROM d WHERE kind <> $2 GROUP BY 1, 2`, waitFirst, waitAgain, waitLate)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[PlatformCount])
}

// MediaWaiting counts the posts waiting, by kind ("again" aside).
func (s *Store) MediaWaiting(ctx context.Context) (map[string]int64, error) {
	out := map[string]int64{waitFirst: 0, waitNoText: 0, waitLate: 0}
	rows, err := s.DB.Query(ctx, `SELECT kind, count(*) FROM analysis.media_waits WHERE kind <> $1 GROUP BY 1`, waitAgain)
	if err != nil {
		return nil, err
	}
	var kind string
	var n int64
	_, err = pgx.ForEachRow(rows, []any{&kind, &n}, func() error { out[kind] = n; return nil })
	return out, err
}

// mediaRead notes what a post's reading saw of its pictures and videos: with
// some, its wait is over; with none, it may be read once more when they come.
func (s *Store) mediaRead(w *pendingWrites, r *ItemResult) {
	it := &r.Item
	if it.Kind != core.KindPost || r.MediaSeen == nil || r.Taken != nil || r.Route != core.RoutePost && r.Route != core.RouteComment {
		return
	}
	if *r.MediaSeen > 0 {
		w.queue(it.ContentID, `DELETE FROM analysis.media_waits WHERE content_id = $1 AND kind <> $2`, it.ContentID, waitAgain)
		return
	}
	if !s.PostWait.Again {
		return
	}
	// Not an old post: its entry, still there, says so.
	w.queue(it.ContentID, `INSERT INTO analysis.media_waits AS w (content_id, created_at, platform, kind, files, until, little)
		SELECT $1, $2, $3, $4, $5, now() + make_interval(secs => $6), $9
		WHERE NOT EXISTS (SELECT 1 FROM analysis.analysis_queue WHERE content_id = $1 AND priority = $7)
		ON CONFLICT (content_id) DO UPDATE SET kind = EXCLUDED.kind, files = EXCLUDED.files, since = now(), until = EXCLUDED.until, little = EXCLUDED.little
		WHERE w.kind <> $8`,
		it.ContentID, it.CreatedAt, it.Platform, waitLate, len(it.MediaIDs), s.PostWait.Late.Seconds(), core.PriorityHistory, waitAgain,
		textnorm.OwnLetters(it.Text) < s.PostWait.Little)
}
