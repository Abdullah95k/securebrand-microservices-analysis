package store

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// PostWait says what happens to a post that isn't whole yet when its turn
// comes (analysis.media_context): files of it weren't read, or didn't even
// come. The zero value: it is read without them, and never again for them.
type PostWait struct {
	// For is how long a new post waits until it is whole, and Client the same
	// for one that concerns a client or is urgent, whose files go before all
	// others (0: it doesn't wait). One that names no file waits First for one to
	// be announced, unless its platform always names them (Names).
	For, Client, First time.Duration
	Names              []string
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

// forClient reports whether a post waits as one that concerns a client does:
// it names one, or is read at once otherwise.
func forClient(p Plan) bool {
	return p.Client || p.Priority == core.PriorityUrgent || p.Lane != core.LaneBatch
}

// waitFor is how long a new post waits at most until it is whole (0: it is
// read as it is). Not as history, whose files mostly go unread.
func (s *Store) waitFor(it *core.Item, p Plan) time.Duration {
	switch {
	case it.Kind != core.KindPost || p.Priority == core.PriorityHistory || s.PostWait.For == 0:
		return 0
	case forClient(p):
		return s.PostWait.Client
	}
	return s.PostWait.For
}

// waitsInBatch reports whether a post may wait for its description before it is
// read: on the batch lane alone, and not as history. The posts of hot and
// clients' accounts don't wait, nor do those that name a client's brand.
func waitsInBatch(it *core.Item, p Plan) bool {
	return it.Kind == core.KindPost && p.Lane == core.LaneBatch && p.Priority == core.PriorityNormal && !p.Client
}

// queueMediaWait notes that a post waits until it is whole, before its queue
// entry is written (mediaUntilSQL reads it). An edit keeps the wait it is in,
// from when the post first came.
func (s *Store) queueMediaWait(b *pgx.Batch, it *core.Item, p Plan, analyzable, seen bool) {
	if it.Kind != core.KindPost || p.Priority == core.PriorityHistory {
		return
	}
	w, wait, client, files := s.PostWait, s.waitFor(it, p), forClient(p), it.Files()
	add := func(kind string, wait time.Duration) {
		// Until when the rest of the post itself is expected.
		rest := time.Duration(-1)
		switch {
		case it.More:
			rest = wait
		case it.TitleOnly && s.TitleWait > 0:
			rest = s.TitleWait
		}
		b.Queue(`INSERT INTO analysis.media_waits (content_id, created_at, platform, kind, files, media_ids, client, until, rest_until)
			VALUES ($1, $2, $3, $4, $5, $6, $7, now() + make_interval(secs => $8), CASE WHEN $9::float8 >= 0 THEN now() + make_interval(secs => $9) END)
			ON CONFLICT (content_id) DO UPDATE SET kind = EXCLUDED.kind, files = EXCLUDED.files, media_ids = EXCLUDED.media_ids,
				client = EXCLUDED.client, since = now(), until = EXCLUDED.until, rest_until = EXCLUDED.rest_until`,
			it.ContentID, it.CreatedAt, it.Platform, kind, len(files), files, client, wait.Seconds(), rest.Seconds())
	}
	switch {
	case !analyzable && w.NoText:
		add(waitNoText, cmp.Or(wait, w.Late))
	case !analyzable:
		return
	case seen && client && w.Client == 0:
		b.Queue(`DELETE FROM analysis.media_waits WHERE content_id = $1 AND kind IN ($2, $3)`, it.ContentID, waitFirst, waitNoText)
		return
	case seen && (w.For > 0 || w.NoText):
		s.queueWaitFiles(b, it)
		// It got its text, or names a client now.
		b.Queue(`UPDATE analysis.media_waits SET kind = $2, client = client OR $4,
			until = CASE WHEN kind = $3 OR $4 AND NOT client THEN least(until, greatest(now(), since + make_interval(secs => $5))) ELSE until END
			WHERE content_id = $1 AND kind IN ($2, $3)`,
			it.ContentID, waitFirst, waitNoText, client, wait.Seconds())
	case wait > 0 && !seen:
		if len(files) == 0 && !it.More {
			if slices.Contains(w.Names, it.Platform) && !it.TitleOnly {
				return // it has none
			}
			wait = min(w.First, wait)
		}
		add(waitFirst, wait)
	default:
		return
	}
	if client && w.Client > 0 {
		b.Queue(filesFirstSQL+` AND owner_content_id = $1`, it.ContentID)
	}
}

// queueWaitFiles keeps what a waiting post names as its files now, and that no
// more of it is to come.
func (s *Store) queueWaitFiles(b *pgx.Batch, it *core.Item) {
	if it.Kind != core.KindPost || s.PostWait.For == 0 && !s.PostWait.NoText {
		return
	}
	files := it.Files()
	b.Queue(`UPDATE analysis.media_waits SET files = $2, media_ids = $3, rest_until = CASE WHEN $4 THEN rest_until END
		WHERE content_id = $1 AND (media_ids <> $3 OR rest_until IS NOT NULL AND NOT $4)`,
		it.ContentID, len(files), files, it.More || it.TitleOnly)
}

// nonNil is ids for a column that isn't NULL.
func nonNil(ids []string) []string {
	if ids == nil {
		return []string{}
	}
	return ids
}

// filesFirstSQL has a client's waiting files read before all others, in real
// time and not in a batch: a page's claim takes the longest due first
// (MediaOrder.Pages), and nothing is due longer.
const filesFirstSQL = `UPDATE analysis.media_jobs SET page = true, batch_off = true, not_before = 'epoch'
	WHERE state = 'pending' AND batch_request IS NULL AND NOT (page AND batch_off)`

// mediaUntilSQL is until when the post $1 waits to be whole (NULL: it
// doesn't).
const mediaUntilSQL = `(SELECT w.until FROM analysis.media_waits w WHERE w.content_id = $1 AND w.kind = '` + waitFirst + `')`

// postFilesSQL looks at the files of the post w.content_id: how many were
// announced (known), how many of them are still to be read (open) or were read,
// when the last came, and how many that it names were neither announced nor
// reported as never to come (lacking).
const postFilesSQL = `CROSS JOIN LATERAL (
		SELECT count(*) AS known, count(*) FILTER (WHERE state = 'pending') AS open, count(*) FILTER (WHERE state = 'done') AS read, max(received_at) AS last
		FROM analysis.media_jobs WHERE owner_content_id = w.content_id) f
	CROSS JOIN LATERAL (
		SELECT count(*) AS lacking FROM unnest(w.media_ids) AS n(media_id)
		WHERE NOT EXISTS (SELECT 1 FROM analysis.media_jobs j WHERE j.media_id IN (n.media_id, 'fb:media:' || n.media_id)) -- core.FileForms
		  AND NOT EXISTS (SELECT 1 FROM analysis.media_never v WHERE v.media_id = n.media_id)) g`

// wholeSQL: nothing more of the post is to come, and each of its files has an
// end. One that names none is whole $1 seconds after the last that was
// announced, or at once if its platform ($2) always names them.
const wholeSQL = `(w.rest_until IS NULL OR w.rest_until <= now()) AND f.open = 0 AND g.lacking = 0
	AND (w.files > 0 OR w.platform = ANY($2::text[]) OR f.known > 0 AND f.last < now() - make_interval(secs => $1))`

// PlatformCount counts posts by platform and what became of them.
type PlatformCount struct {
	Platform, What string
	N              int64
}

// neverKept is how long it is remembered that a file will never come: longer
// than any post waits for it.
const neverKept = 7 * 24 * time.Hour

// EndMediaWaits lets the posts go that are whole, or that waited long enough,
// and reports them. Whole: "ready" (at least one file was read), "unread"
// (each has an end, none could be read) or "none" (it has none). Waited long enough: "missing" (a file
// it names never came, and nobody said that it won't), "rest" (its own page
// never came), "unfinished" (its files came, and aren't read yet) or "none" (it
// has none). What a client's post waits for goes before all other files, and so
// does, after a third of the time, what any other waits for.
func (s *Store) EndMediaWaits(ctx context.Context) ([]PlatformCount, error) {
	var out []PlatformCount
	_, err := s.alone(ctx, "analysis.media_waits", func() error {
		const longest = `w.since + make_interval(secs => CASE WHEN w.client THEN $4::float8 ELSE $3::float8 END)`
		rows, err := s.DB.Query(ctx, `
			WITH a AS MATERIALIZED (
				SELECT w.content_id, w.platform, `+longest+` AS longest,
					CASE WHEN `+wholeSQL+` THEN CASE WHEN f.read > 0 THEN 'ready' WHEN f.known > 0 OR w.files > 0 THEN 'unread' ELSE 'none' END
						WHEN (f.known > 0 OR w.files > 0) AND w.until < `+longest+` AND `+longest+` > now() THEN 'longer'
						WHEN w.until <= now() THEN CASE WHEN g.lacking > 0 THEN 'missing' WHEN w.rest_until > w.since + make_interval(secs => $5) THEN 'rest'
							WHEN f.known > 0 THEN 'unfinished' ELSE 'none' END END AS what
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
			g AS MATERIALIZED ( -- one whose entry another job holds just now goes the next minute
				SELECT e.content_id, e.platform, e.what FROM e WHERE e.what <> 'longer' AND NOT EXISTS (
					SELECT 1 FROM analysis.analysis_queue q WHERE q.content_id = e.content_id AND q.not_before > now()
					  AND q.attempts = 0 AND q.last_error IS NULL AND q.lease_until IS NULL AND NOT EXISTS (SELECT 1 FROM q AS h WHERE h.content_id = e.content_id))),
			d AS (
				DELETE FROM analysis.media_waits m USING g WHERE m.content_id = g.content_id)
			SELECT platform, what, count(*) FROM g GROUP BY 1, 2`,
			s.PostWait.First.Seconds(), nonNil(s.PostWait.Names), s.PostWait.For.Seconds(), s.PostWait.Client.Seconds(), s.TitleWait.Seconds())
		if err != nil {
			return err
		}
		if out, err = pgx.CollectRows(rows, pgx.RowToStructByPos[PlatformCount]); err != nil || s.PostWait.For == 0 {
			return err
		}
		if _, err := s.DB.Exec(ctx, `UPDATE analysis.media_jobs SET page = true WHERE media_id IN (
			SELECT j.media_id FROM analysis.media_waits w JOIN analysis.media_jobs j ON j.owner_content_id = w.content_id
			WHERE w.kind IN ($1, $2) AND w.since < now() - make_interval(secs => $3) AND j.state = 'pending' AND NOT j.page
			FOR UPDATE OF j SKIP LOCKED)`, waitFirst, waitNoText, (s.PostWait.For / 3).Seconds()); err != nil {
			return fmt.Errorf("files that are waited for long: %w", err)
		}
		_, err = s.DB.Exec(ctx, `DELETE FROM analysis.media_never WHERE at < now() - make_interval(secs => $1)`, neverKept.Seconds())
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

// MediaCame returns up to limit such posts: those without text (Read is nil;
// also one that waited long enough, with what was read of it), or those read
// without their files. Those with little text first, then the
// last read: a day allows only so many, and what is left over should be what
// matters least.
func (s *Store) MediaCame(ctx context.Context, noText bool, limit int) ([]LateMedia, error) {
	kind := waitLate
	if noText {
		kind = waitNoText
	}
	rows, err := s.DB.Query(ctx, `SELECT w.created_at, w.content_id FROM analysis.media_waits w `+postFilesSQL+`
		WHERE w.kind = $3 AND f.read > 0 AND (w.until > now() AND `+wholeSQL+` OR w.until <= now() AND $3 = '`+waitNoText+`')
		ORDER BY w.little DESC, w.since DESC, w.content_id LIMIT $4`, s.PostWait.First.Seconds(), nonNil(s.PostWait.Names), kind, limit)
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
// "no_files" (read, and none was ever announced). One without a text can only be
// read by its files, so it is kept for PostWait.Late, and read by the first that
// comes after its own time (MediaCame): that is no second reading.
func (s *Store) ExpireMediaWaits(ctx context.Context) ([]PlatformCount, error) {
	rows, err := s.DB.Query(ctx, `WITH d AS (
			DELETE FROM analysis.media_waits w WHERE kind <> $1 AND until <= now() AND NOT (kind = $4 AND (
				since > now() - make_interval(secs => $5) OR EXISTS (
				SELECT 1 FROM analysis.media_jobs m WHERE m.owner_content_id = w.content_id AND m.state = 'done'))) -- MediaCame's
			RETURNING content_id, platform, kind, files)
		SELECT platform, CASE WHEN kind = $3 AND files = 0 AND NOT EXISTS (
			SELECT 1 FROM analysis.media_jobs m WHERE m.owner_content_id = d.content_id) THEN 'no_files' ELSE kind END, count(*)
		FROM d WHERE kind <> $2 GROUP BY 1, 2`, waitFirst, waitAgain, waitLate, waitNoText, s.PostWait.Late.Seconds())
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
