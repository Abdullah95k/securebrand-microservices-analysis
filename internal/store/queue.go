package store

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// Claimed is a queue entry leased to a worker, with its item.
type Claimed struct {
	Item     core.Item
	Route    string
	Lane     string
	Priority int
	Reason   string
	Attempts int
	// LastError is why the entry came back last time ("" if it never
	// failed): see ItemFault.
	LastError string
	// Old is a history entry's place in the order old items are read in, 1
	// first (oldPlace), while NewestFirst is on; 0 otherwise.
	Old int
	// Sample: it was claimed before the others as one of the sample
	// (Store.SampleFirst).
	Sample bool
}

// ItemFault reports whether a queue entry's last failure was about its own
// answer: invalid or truncated output, missing from the answer, or refused.
// Only such an entry is sent alone when retried; one that came back for
// another reason (never sent, aborted, errored or expired in its batch, no
// result) groups as usual. itemFaultSQL is the same test in SQL.
func ItemFault(lastError string) bool {
	for _, p := range []string{"invalid", "truncated", "refused"} {
		if strings.HasPrefix(lastError, p) {
			return true
		}
	}
	return strings.Contains(lastError, "missing from the answer")
}

const itemFaultSQL = `(coalesce(last_error, '') LIKE 'invalid%' OR coalesce(last_error, '') LIKE 'truncated%'
	OR coalesce(last_error, '') LIKE 'refused%' OR coalesce(last_error, '') LIKE '%missing from the answer%')`

type maxPriorityKey struct{}

// LiveOnly marks a claim's context so it takes only live entries (urgent
// or normal priority), never background ones or history: the comment
// sample and history wait while the day's spend is past their share of the
// cap (Budget.Reserved; owner D-093).
func LiveOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, maxPriorityKey{}, core.PriorityNormal)
}

// NoHistory marks a claim's context so it takes every entry but history,
// which waits while its route's spend is past its share of the cap
// (Budget.HistoryWaits).
func NoHistory(ctx context.Context) context.Context {
	return context.WithValue(ctx, maxPriorityKey{}, core.PriorityBackground)
}

type oldOnlyKey struct{}

// oldOnly marks a claim's context so it takes history alone: what the line
// for old text pays (analysis.history.line).
func oldOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, oldOnlyKey{}, true)
}

type fullOnlyKey struct{}

// fullOnly marks a claim's context so its top-ups take the old items of the
// set read in full (core.OldFull) and nothing else. Without it they leave
// those alone.
func fullOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, fullOnlyKey{}, true)
}

// minPriority is the highest priority (lowest number) a claim takes.
func minPriority(ctx context.Context) int {
	if only, _ := ctx.Value(oldOnlyKey{}).(bool); only {
		return core.PriorityHistory
	}
	return core.PriorityUrgent
}

// maxPriority is the lowest priority (highest number) a claim takes.
func maxPriority(ctx context.Context) int {
	if p, ok := ctx.Value(maxPriorityKey{}).(int); ok {
		return p
	}
	return core.PriorityHistory
}

// Claim leases up to limit queue entries of a lane and route, oldest first
// within priority, enqueued at least minAge ago (so a thread's siblings can
// arrive), and loads their items, returned in that order. With LiveOnly
// it takes no background entries and no history, with NoHistory no history.
func (s *Store) Claim(ctx context.Context, lane, route string, limit int, lease, minAge time.Duration) ([]Claimed, error) {
	rows, err := s.DB.Query(ctx, `
		WITH c AS (
			SELECT content_id, route FROM analysis.analysis_queue
			WHERE lane = $1 AND route = $2 AND not_before <= now()
			  AND (lease_until IS NULL OR lease_until < now())
			  AND enqueued_at <= now() - make_interval(secs => $5) AND priority <= $6
			ORDER BY priority, enqueued_at
			LIMIT $3 FOR UPDATE SKIP LOCKED),
		u AS (
			UPDATE analysis.analysis_queue q SET lease_until = now() + make_interval(secs => $4), attempts = q.attempts + 1
			FROM c WHERE q.content_id = c.content_id AND q.route = c.route
			RETURNING q.content_id, q.created_at, q.route, q.lane, q.priority, q.reason, q.attempts, q.enqueued_at, q.last_error)
		-- Oldest first, as claimed: groups and their requests follow this order.
		SELECT content_id, created_at, route, lane, priority, reason, attempts, coalesce(last_error, '') FROM u
		ORDER BY priority, enqueued_at, content_id`,
		lane, route, limit, lease.Seconds(), minAge.Seconds(), maxPriority(ctx))
	if err != nil {
		return nil, err
	}
	var out []Claimed
	for rows.Next() {
		var c Claimed
		if err := rows.Scan(&c.Item.ContentID, &c.Item.CreatedAt, &c.Route, &c.Lane, &c.Priority, &c.Reason, &c.Attempts, &c.LastError); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(out) == 0 {
		return nil, err
	}
	return s.loadClaimed(ctx, out)
}

// ClaimShared is Claim shared across platforms (an item's platform is the
// code before the first ':' of its content ID): each platform waiting in
// the lane and route gets an equal share of the limit (at least 1) of its
// oldest live entries (priority normal or urgent, not background), and
// whatever is left is claimed oldest first across all of them, as Claim
// does, so a platform with less than its share leaves the rest to the
// others and history still comes after every other entry. Claiming
// only the oldest held a new collector's items behind a backlog of older
// ones for days (Instagram, 11 Nov).
//
// With recent > 0, live entries published within recent of now come first
// (CLIENT-REQ-018, 12 Nov): each platform's share takes its recent entries
// before its older ones, and what is left takes the recent entries of all
// platforms before the oldest of all. Recent entries go oldest queued
// first among themselves, and an entry stops counting as recent once its
// item is older than recent, so the backlog still drains, oldest first,
// whenever fewer recent entries wait than a round claims.
//
// With s.NewestFirst, history is claimed in its own order (claimOld), still
// behind every other entry.
//
// With s.PostsFirst, a claim of the comment route starts with the new short
// posts waiting there (claimPosts), and only what they leave is shared out as
// above. With s.SampleFirst the sample's recent comments come next
// (claimWithSample).
func (s *Store) ClaimShared(ctx context.Context, lane, route string, limit int, lease, recent time.Duration) ([]Claimed, error) {
	if route != core.RouteComment {
		return s.claimShared(ctx, lane, route, limit, lease, recent)
	}
	var posts []Claimed
	if s.PostsFirst {
		var err error
		if posts, err = s.claimPosts(ctx, lane, route, limit, lease, recent); err != nil || len(posts) >= limit {
			return posts, err
		}
	}
	claim := s.claimShared
	if s.SampleFirst > 0 && lane == core.LaneBatch {
		claim = s.claimWithSample
	}
	more, err := claim(ctx, lane, route, limit-len(posts), lease, recent)
	return append(posts, more...), err
}

// newPostsWaiting are the new posts (priority urgent or normal) of a lane ($1)
// and route ($2) free to claim. analysis_queue_live_posts_idx holds the new
// posts alone: its condition stands here as it does there, so it is used.
const newPostsWaiting = `q.lane = $1 AND q.route = $2 AND q.priority <= 1 AND (q.thread_id IS NULL OR q.thread_id = q.content_id)
			  AND q.not_before <= now() AND (q.lease_until IS NULL OR q.lease_until < now())`

// claimPosts leases up to limit new posts (priority urgent or normal) of a
// lane and route, the platforms taking turns: each platform's first, then
// each one's second, and so on, so one with few leaves the rest to the others.
// A platform's own go as in ClaimShared: published within recent first, then
// the longest waiting.
func (s *Store) claimPosts(ctx context.Context, lane, route string, limit int, lease, recent time.Duration) ([]Claimed, error) {
	var cutoff time.Time
	if recent > 0 {
		cutoff = time.Now().Add(-recent)
	}
	cs, err := s.claimRows(ctx, `
		WITH p AS (
			SELECT q.content_id, q.route, q.enqueued_at, row_number() OVER (PARTITION BY split_part(q.content_id, ':', 1)
			       ORDER BY q.priority, q.created_at < $5, q.enqueued_at, q.content_id) AS turn
			FROM analysis.analysis_queue q WHERE `+newPostsWaiting+`),
		c AS (
			SELECT q.content_id, q.route FROM p JOIN analysis.analysis_queue q ON q.content_id = p.content_id AND q.route = p.route
			WHERE `+newPostsWaiting+`
			ORDER BY p.turn, p.enqueued_at
			LIMIT $3 FOR UPDATE OF q SKIP LOCKED),
		u AS (
			UPDATE analysis.analysis_queue q SET lease_until = now() + make_interval(secs => $4), attempts = q.attempts + 1
			FROM c WHERE q.content_id = c.content_id AND q.route = c.route
			RETURNING q.content_id, q.created_at, q.route, q.lane, q.priority, q.reason, q.attempts, q.enqueued_at, q.last_error)
		SELECT content_id, created_at, route, lane, priority, reason, attempts, coalesce(last_error, '') FROM u
		ORDER BY priority, enqueued_at, content_id`,
		lane, route, limit, lease.Seconds(), cutoff)
	if err != nil || len(cs) == 0 {
		return nil, err
	}
	return s.loadClaimed(ctx, cs)
}

// claimShared is ClaimShared without PostsFirst.
func (s *Store) claimShared(ctx context.Context, lane, route string, limit int, lease, recent time.Duration) ([]Claimed, error) {
	codes, err := s.queuePlatforms(ctx, lane, route)
	if err != nil || len(codes) == 0 {
		return nil, err
	}
	var out []Claimed
	take := func(cs []Claimed, err error) error {
		if err != nil {
			return err
		}
		if len(cs) > 0 {
			if cs, err = s.loadClaimed(ctx, cs); err != nil {
				return err
			}
		}
		out = append(out, cs...)
		return nil
	}
	var cutoff time.Time
	if recent > 0 {
		cutoff = time.Now().Add(-recent)
	}
	if len(codes) > 1 || recent > 0 {
		share := max(1, limit/len(codes))
		room := make([]int, len(codes))
		for i := range room {
			room[i] = share
		}
		if recent > 0 {
			if err := take(s.claimRecent(ctx, lane, route, codes, room, share*len(codes), lease, cutoff)); err != nil {
				return out, err
			}
			at := map[string]int{}
			for i, c := range codes {
				at[c] = i
			}
			for _, c := range out {
				if i, ok := at[core.PlatformCode(c.Item.ContentID)]; ok {
					room[i]--
				}
			}
		}
		if len(codes) > 1 {
			if err := take(s.claimOldestLive(ctx, lane, route, codes, room, lease)); err != nil {
				return out, err
			}
		}
	}
	// With one platform, its share was the whole limit: no recent entry is
	// left to take.
	if rest := limit - len(out); rest > 0 && recent > 0 && len(codes) > 1 {
		room := make([]int, len(codes))
		for i := range room {
			room[i] = rest
		}
		if err := take(s.claimRecent(ctx, lane, route, codes, room, rest, lease, cutoff)); err != nil {
			return out, err
		}
	}
	// History, which comes after every other entry, has an order of its own
	// with NewestFirst.
	old := s.NewestFirst && lane == core.LaneBatch && maxPriority(ctx) >= core.PriorityHistory
	if rest := limit - len(out); rest > 0 {
		cctx := ctx
		if old {
			cctx = NoHistory(ctx)
		}
		more, err := s.Claim(cctx, lane, route, rest, lease, 0)
		if err != nil {
			return out, err
		}
		out = append(out, more...)
	}
	if rest := limit - len(out); rest > 0 && old {
		more, err := s.claimOld(ctx, lane, route, codes, rest, lease)
		if err != nil {
			return out, err
		}
		out = append(out, more...)
	}
	return out, nil
}

// livePriorities are the priorities a recent claim takes, in order.
var livePriorities = []int{core.PriorityUrgent, core.PriorityNormal}

// claimRecent leases up to room[i] live entries of platform codes[i]
// published at or after cutoff, at most limit in all: by priority, then
// oldest queued first. An item can't be queued before it was published, so
// an entry published at or after cutoff was queued at or after it too:
// that bound lets each platform and priority read only its entries queued
// since cutoff from analysis_queue_platform_idx, not its whole backlog.
func (s *Store) claimRecent(ctx context.Context, lane, route string, codes []string, room []int, limit int, lease time.Duration, cutoff time.Time) ([]Claimed, error) {
	if limit <= 0 {
		return nil, nil
	}
	return s.claimRows(ctx, `
		WITH c AS (
			SELECT x.content_id, x.route FROM unnest($3::text[], $4::int[]) AS p(code, n)
			CROSS JOIN LATERAL (
				SELECT y.content_id, y.route, y.priority, y.enqueued_at FROM unnest($8::int[]) WITH ORDINALITY AS r(pri, o)
				CROSS JOIN LATERAL (
					SELECT content_id, route, priority, enqueued_at FROM analysis.analysis_queue
					WHERE lane = $1 AND route = $2 AND split_part(content_id, ':', 1) = p.code AND priority = r.pri
					  AND enqueued_at >= $7 AND created_at >= $7
					  AND not_before <= now() AND (lease_until IS NULL OR lease_until < now())
					ORDER BY enqueued_at
					LIMIT p.n FOR UPDATE SKIP LOCKED) y
				WHERE p.n > 0
				ORDER BY r.o, y.enqueued_at
				LIMIT p.n) x
			ORDER BY x.priority, x.enqueued_at
			LIMIT $5),
		u AS (
			UPDATE analysis.analysis_queue q SET lease_until = now() + make_interval(secs => $6), attempts = q.attempts + 1
			FROM c WHERE q.content_id = c.content_id AND q.route = c.route
			RETURNING q.content_id, q.created_at, q.route, q.lane, q.priority, q.reason, q.attempts, q.enqueued_at, q.last_error)
		SELECT content_id, created_at, route, lane, priority, reason, attempts, coalesce(last_error, '') FROM u
		ORDER BY priority, enqueued_at, content_id`,
		lane, route, codes, room, limit, lease.Seconds(), cutoff, livePriorities)
}

// claimOldestLive leases up to room[i] of the oldest live entries of
// platform codes[i] (priority normal or urgent, not background).
func (s *Store) claimOldestLive(ctx context.Context, lane, route string, codes []string, room []int, lease time.Duration) ([]Claimed, error) {
	return s.claimRows(ctx, `
		WITH c AS (
			SELECT x.content_id, x.route FROM unnest($3::text[], $4::int[]) AS p(code, n)
			CROSS JOIN LATERAL (
				SELECT content_id, route FROM analysis.analysis_queue
				WHERE lane = $1 AND route = $2 AND split_part(content_id, ':', 1) = p.code AND priority <= $6
				  AND not_before <= now() AND (lease_until IS NULL OR lease_until < now())
				ORDER BY priority, enqueued_at
				LIMIT greatest(p.n, 0) FOR UPDATE SKIP LOCKED) x),
		u AS (
			UPDATE analysis.analysis_queue q SET lease_until = now() + make_interval(secs => $5), attempts = q.attempts + 1
			FROM c WHERE q.content_id = c.content_id AND q.route = c.route
			RETURNING q.content_id, q.created_at, q.route, q.lane, q.priority, q.reason, q.attempts, q.enqueued_at, q.last_error)
		SELECT content_id, created_at, route, lane, priority, reason, attempts, coalesce(last_error, '') FROM u
		ORDER BY priority, enqueued_at, content_id`,
		lane, route, codes, room, lease.Seconds(), core.PriorityNormal)
}

// claimRows runs a claim query returning content_id, created_at, route,
// lane, priority, reason, attempts and last_error, in its order.
func (s *Store) claimRows(ctx context.Context, sql string, args ...any) ([]Claimed, error) {
	rows, err := s.DB.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Claimed
	for rows.Next() {
		var c Claimed
		if err := rows.Scan(&c.Item.ContentID, &c.Item.CreatedAt, &c.Route, &c.Lane, &c.Priority, &c.Reason, &c.Attempts, &c.LastError); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// queuePlatforms lists the platform codes waiting in a lane and route,
// skipping from one code to the next through analysis_queue_platform_idx
// rather than reading every entry.
func (s *Store) queuePlatforms(ctx context.Context, lane, route string) ([]string, error) {
	rows, err := s.DB.Query(ctx, `
		WITH RECURSIVE codes AS (
			(SELECT split_part(content_id, ':', 1) AS code FROM analysis.analysis_queue
			 WHERE lane = $1 AND route = $2 ORDER BY split_part(content_id, ':', 1) LIMIT 1)
			UNION ALL
			SELECT (SELECT split_part(q.content_id, ':', 1) FROM analysis.analysis_queue q
			        WHERE q.lane = $1 AND q.route = $2 AND split_part(q.content_id, ':', 1) > codes.code
			        ORDER BY split_part(q.content_id, ':', 1) LIMIT 1)
			FROM codes WHERE codes.code IS NOT NULL)
		SELECT code FROM codes WHERE code IS NOT NULL`, lane, route)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ClaimThreads tops up a claim with more waiting entries of the given
// threads (same lane and route): up to room[i] for threads[i], oldest first
// within priority, and at most limit in all, threads in the order given.
// Entries whose last failure was about their own answer (ItemFault) are
// not taken: they go alone when claimed in turn. A round's requests then
// carry a thread's waiting comments together, so the cached prompt is read
// once for many of them.
//
// With s.NewestFirst, history joins only up to its place old (the last one
// the round has come to, Claimed.Old; 0: none), the newest published
// first: a top-up brings no old comment, and no older post of a page, ahead
// of its turn.
func (s *Store) ClaimThreads(ctx context.Context, lane, route string, threads []string, room []int, limit int, lease time.Duration, old int) ([]Claimed, error) {
	return s.claimBy(ctx, "thread_id", lane, route, threads, room, limit, lease, old)
}

// ClaimPages is ClaimThreads for short posts: more waiting short posts of
// the given pages (queue entries carrying the page: QueueSource), so a
// request carries a page's posts together, with the page's context once.
func (s *Store) ClaimPages(ctx context.Context, lane, route string, pages []string, room []int, limit int, lease time.Duration, old int) ([]Claimed, error) {
	return s.claimBy(ctx, "source_id", lane, route, pages, room, limit, lease, old)
}

// claimBy claims up to room[i] waiting entries whose column col (thread_id
// or source_id, both indexed for this) is keys[i], at most limit in all.
func (s *Store) claimBy(ctx context.Context, col, lane, route string, keys []string, room []int, limit int, lease time.Duration, old int) ([]Claimed, error) {
	if len(keys) == 0 || len(keys) != len(room) || limit <= 0 {
		return nil, nil
	}
	if col != "thread_id" && col != "source_id" {
		return nil, fmt.Errorf("claim by %q", col)
	}
	due := `not_before <= now()`
	if s.CompanyWait > 0 {
		// A post's comments go together: one whose wait is over brings those
		// still waiting for company.
		due = `(not_before <= now() OR ` + waitsForCompanySQL + `)`
	}
	full, _ := ctx.Value(fullOnlyKey{}).(bool)
	const place = `(old_order + CASE WHEN created_at < $9 THEN 3 ELSE 0 END)`
	order := `priority, enqueued_at`
	if s.NewestFirst {
		order = `priority, CASE WHEN priority = 3 THEN ` + place + ` END, CASE WHEN priority = 3 THEN created_at END DESC, enqueued_at`
	} else {
		old = anyOld
	}
	rows, err := s.DB.Query(ctx, `
		WITH c AS (
			SELECT x.content_id, x.route FROM unnest($3::text[], $4::int[]) AS t(key, room)
			CROSS JOIN LATERAL (
				SELECT content_id, route FROM analysis.analysis_queue
				WHERE `+col+` = t.key AND route = $2 AND lane = $1 AND NOT `+itemFaultSQL+`
				  AND `+due+` AND (lease_until IS NULL OR lease_until < now()) AND priority BETWEEN $10 AND $7
				  AND NOT ($12 AND priority = 2 AND old_order <> 2)
				  AND CASE WHEN $11 THEN old_order = 9
					ELSE priority < 3 OR old_order <> 9 AND ($8::int >= 7 OR old_order > 0 AND `+place+` <= $8::int) END
				ORDER BY `+order+`
				LIMIT t.room FOR UPDATE SKIP LOCKED) x
			LIMIT $5),
		u AS (
			UPDATE analysis.analysis_queue q SET lease_until = now() + make_interval(secs => $6), attempts = q.attempts + 1
			FROM c WHERE q.content_id = c.content_id AND q.route = c.route
			RETURNING q.content_id, q.created_at, q.route, q.lane, q.priority, q.reason, q.attempts, q.enqueued_at, q.last_error)
		SELECT content_id, created_at, route, lane, priority, reason, attempts, coalesce(last_error, '') FROM u
		ORDER BY priority, enqueued_at, content_id`,
		lane, route, keys, room, limit, lease.Seconds(), maxPriority(ctx), old, s.oldFrom(), minPriority(ctx), full, onlyNeeded(ctx))
	if err != nil {
		return nil, err
	}
	var out []Claimed
	for rows.Next() {
		var c Claimed
		if err := rows.Scan(&c.Item.ContentID, &c.Item.CreatedAt, &c.Route, &c.Lane, &c.Priority, &c.Reason, &c.Attempts, &c.LastError); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(out) == 0 {
		return nil, err
	}
	return s.loadClaimed(ctx, out)
}

// waitForCompany is how long a new entry waits for others of its post
// (CompanyWait): only a comment read as one of the top, of the sample or of
// the set read in full, on
// the batch lane and not of history, whose requests are full anyway.
func (s *Store) waitForCompany(it *core.Item, p Plan, read string) time.Duration {
	waits := read == core.ReadTop || read == core.ReadSample || p.Full && read == core.ReadHot
	if it.Kind == core.KindPost || it.ThreadID == "" || !waits ||
		p.Lane != core.LaneBatch || p.Priority != core.PriorityNormal && p.Priority != core.PriorityBackground {
		return 0
	}
	return s.CompanyWait
}

// waitsForCompanySQL: a comment's entry never claimed yet that isn't due waits
// for others of its post, not after a failure. (A post's waits for its pictures
// and videos: PostWait.)
const waitsForCompanySQL = `thread_id <> content_id AND attempts = 0 AND last_error IS NULL AND lease_until IS NULL AND not_before > now()`

// FullThreads ends the wait (CompanyWait) of the comments of every post that
// has enough of them waiting to fill a request, size of them: more company
// makes it no cheaper.
func (s *Store) FullThreads(ctx context.Context, route string, size int) (int, error) {
	tag, err := s.DB.Exec(ctx, `
		WITH w AS MATERIALIZED (
			SELECT content_id, thread_id FROM analysis.analysis_queue
			WHERE lane = $1 AND route = $2 AND priority IN ($3, $4) AND `+waitsForCompanySQL+`),
		c AS (
			SELECT q.content_id, q.route FROM analysis.analysis_queue q
			JOIN w ON w.content_id = q.content_id
			WHERE q.route = $2 AND w.thread_id IN (SELECT thread_id FROM w GROUP BY thread_id HAVING count(*) >= $5)
			FOR UPDATE OF q SKIP LOCKED)
		UPDATE analysis.analysis_queue q SET not_before = now() FROM c WHERE q.content_id = c.content_id AND q.route = c.route`,
		core.LaneBatch, route, core.PriorityNormal, core.PriorityBackground, size)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// postRoutes are the routes a post's first reading waits on, by its length
// (core.RouteFor), as an SQL array.
const postRoutes = `ARRAY['` + core.RouteComment + `', '` + core.RoutePost + `']`

// PostsToTheirRoute takes up to limit posts of more than shortChars
// characters off the comments' route, where they no longer belong: they came
// first with a shorter text (until 29 December such a post stayed there, and
// waited on the posts' route too), or grouping.post_short_chars went down
// since. moved ones wait on the posts' route from now on, in the same place;
// done ones have been read with this text already and wait no more. An entry
// a request carries stays with it.
func (s *Store) PostsToTheirRoute(ctx context.Context, shortChars, limit int) (moved, done int, err error) {
	err = s.DB.QueryRow(ctx, `
		WITH w AS (
			SELECT q.content_id, q.route, i.state = 'analyzed' AND i.analyzed_hash IS NOT DISTINCT FROM i.text_hash AS was_read
			FROM analysis.analysis_queue q
			JOIN analysis.content_index i ON i.content_id = q.content_id
			JOIN analysis.content_items c ON c.created_at = i.created_at AND c.content_id = i.content_id
			WHERE q.route = $3 AND (q.thread_id IS NULL OR q.thread_id = q.content_id) AND q.reason IN ('new', 'edit')
			  AND q.request_id IS NULL AND (q.lease_until IS NULL OR q.lease_until < now())
			  AND c.kind = 'post' AND char_length(c.text) > $1
			LIMIT $2 FOR UPDATE OF q SKIP LOCKED),
		gone AS (
			DELETE FROM analysis.analysis_queue q USING w WHERE q.content_id = w.content_id AND q.route = w.route
			RETURNING q.*, w.was_read),
		put AS (
			INSERT INTO analysis.analysis_queue (content_id, route, created_at, thread_id, lane, priority, reason, enqueued_at, not_before,
				attempts, last_error, old_order)
			SELECT content_id, $4, created_at, thread_id, lane, priority, reason, enqueued_at, not_before, attempts, last_error, old_order
			FROM gone WHERE NOT was_read
			ON CONFLICT (content_id, route) DO UPDATE SET priority = LEAST(analysis.analysis_queue.priority, EXCLUDED.priority))
		SELECT count(*) FILTER (WHERE NOT was_read), count(*) FILTER (WHERE was_read) FROM gone`,
		shortChars, limit, core.RouteComment, core.RoutePost).Scan(&moved, &done)
	return moved, done, err
}

// QueueSource is the page a queue entry carries: a short post's (a post on
// the comment route, grouped by page), so ClaimPages can find it; nil for
// every other entry.
func QueueSource(it core.Item, route string) *string {
	if it.Kind == core.KindPost && route == core.RouteComment {
		return nilIfEmpty(it.SourceID)
	}
	return nil
}

// loadClaimed fills the claimed entries' items; entries whose item vanished
// (erased) are dropped from the queue.
func (s *Store) loadClaimed(ctx context.Context, cs []Claimed) ([]Claimed, error) {
	ats := make([]time.Time, len(cs))
	ids := make([]string, len(cs))
	for i, c := range cs {
		ats[i], ids[i] = c.Item.CreatedAt, c.Item.ContentID
	}
	items, err := s.LoadItems(ctx, ats, ids)
	if err != nil {
		return nil, err
	}
	out := cs[:0]
	var gone []string
	for _, c := range cs {
		it, ok := items[c.Item.ContentID]
		noText := it.Text == "" && c.Reason != ReasonMedia // a post's pictures may say it all
		if !ok || noText || it.Status == core.StatusRedacted {
			gone = append(gone, c.Item.ContentID)
			continue
		}
		c.Item = it
		if s.NewestFirst && c.Priority == core.PriorityHistory {
			c.Old = s.oldPlace(it.ContentID, it.CreatedAt)
		}
		out = append(out, c)
	}
	if len(gone) > 0 {
		if _, err := s.DB.Exec(ctx, `DELETE FROM analysis.analysis_queue WHERE content_id = ANY($1)`, gone); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// LoadItems loads items by primary key.
func (s *Store) LoadItems(ctx context.Context, createdAt []time.Time, ids []string) (map[string]core.Item, error) {
	return loadItems(ctx, s.DB, createdAt, ids)
}

// querier runs a query on the pool or in a transaction.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func loadItems(ctx context.Context, q querier, createdAt []time.Time, ids []string) (map[string]core.Item, error) {
	rows, err := q.Query(ctx, `
		SELECT c.content_id, c.created_at, c.platform, c.kind, c.source_id, coalesce(c.source_name, ''), coalesce(c.thread_id, ''),
		       coalesce(c.parent_id, ''), c.author_key, c.author_is_source, coalesce(c.text, ''), coalesce(c.lang_hint, ''),
		       coalesce(c.hashtags, '{}'), coalesce(c.media_ids, '{}'), c.status, coalesce(c.tag_spans, '{}'),
		       c.content_version, c.depth, coalesce(c.author_id, ''), coalesce(c.read_reason, '')
		FROM unnest($1::timestamptz[], $2::text[]) AS k(created_at, content_id)
		JOIN analysis.content_items c ON c.created_at = k.created_at AND c.content_id = k.content_id`, createdAt, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]core.Item{}
	for rows.Next() {
		var it core.Item
		var spans []int32
		if err := rows.Scan(&it.ContentID, &it.CreatedAt, &it.Platform, &it.Kind, &it.SourceID, &it.SourceName, &it.ThreadID,
			&it.ParentID, &it.AuthorKey, &it.AuthorIsSource, &it.Text, &it.LangHint, &it.Hashtags, &it.MediaIDs, &it.Status, &spans,
			&it.Version, &it.Depth, &it.AuthorID, &it.ReadReason); err != nil {
			return nil, err
		}
		it.RemoveSpans = textnorm.IntsToSpans(spans)
		out[it.ContentID] = it
	}
	return out, rows.Err()
}

// ItemsByID loads items by content id through the index (thread posts and
// parent comments).
func (s *Store) ItemsByID(ctx context.Context, ids []string) (map[string]core.Item, error) {
	if len(ids) == 0 {
		return map[string]core.Item{}, nil
	}
	rows, err := s.DB.Query(ctx, `SELECT content_id, created_at FROM analysis.content_index WHERE content_id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	var ats []time.Time
	var keys []string
	for rows.Next() {
		var id string
		var at time.Time
		if err := rows.Scan(&id, &at); err != nil {
			rows.Close()
			return nil, err
		}
		ats, keys = append(ats, at), append(keys, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return s.LoadItems(ctx, ats, keys)
}

// RequestRow is a provider request recorded before it is sent.
type RequestRow struct {
	ID         uuid.UUID
	BatchID    string
	Route      string
	Lane       string
	Provider   string
	Model      string
	Fallback   bool
	ContentIDs []string
	// InputHashes are the items' input hashes when sent, in ContentIDs order.
	InputHashes [][]byte
	// MediaSeen is how many of a post's pictures and videos went with each
	// item, in the same order (nil: the settings give none).
	MediaSeen []int16
	// EstCostUSD is the expected cost; EstMaxUSD the worst case (the
	// prefix missing the cache), at least EstCostUSD (0: EstCostUSD).
	EstCostUSD, EstMaxUSD float64
	// Line: which money pays it (LineDay: the day's budget).
	Line Line
}

// StartRequest records a provider request and ties its queue entries to it.
func (s *Store) StartRequest(ctx context.Context, r RequestRow) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := insertRequest(ctx, tx, r); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE analysis.analysis_queue SET request_id = $1 WHERE content_id = ANY($2) AND route = $3`,
			r.ID, r.ContentIDs, r.Route)
		return err
	})
}

// insertRequest records a provider request.
func insertRequest(ctx context.Context, tx pgx.Tx, r RequestRow) error {
	_, err := tx.Exec(ctx, `INSERT INTO analysis.provider_requests (request_id, batch_id, route, lane, provider, model,
		items, content_ids, input_hashes, status, fallback, est_cost_usd, est_max_usd, old_line, full_line, media_seen)
		VALUES ($1, NULLIF($2,''), $3, $4, $5, $6, $7, $8, $9, 'submitted', $10, $11, $12, $13, $14, $15)`,
		r.ID, r.BatchID, r.Route, r.Lane, r.Provider, r.Model, len(r.ContentIDs), r.ContentIDs, r.InputHashes, r.Fallback,
		r.EstCostUSD, max(r.EstMaxUSD, r.EstCostUSD), r.Line == LineOld, r.Line == LineFull, r.MediaSeen)
	return err
}

// SetBatchID records the provider batch of submitted requests, and leases
// their queue entries for lease (the batch's lifetime): until then they
// were leased only for the submission (batch.submit_lease).
func (s *Store) SetBatchID(ctx context.Context, batchID, providerName, model, route string, ids []uuid.UUID, lease time.Duration) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO analysis.provider_batches (batch_id, provider, model, route, status, requests)
			VALUES ($1, $2, $3, $4, 'in_progress', $5) ON CONFLICT (batch_id) DO NOTHING`,
			batchID, providerName, model, route, len(ids)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE analysis.provider_requests SET batch_id = $1 WHERE request_id = ANY($2)`, batchID, ids); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE analysis.analysis_queue SET lease_until = now() + make_interval(secs => $2)
			WHERE request_id = ANY($1)`, ids, lease.Seconds())
		return err
	})
}

// ReleaseStrandedBatch gives back batch-lane work that a process claimed
// but never sent: it stopped (a crash, a restart) or failed between the
// claim and the provider's answer. It finds
//   - requests recorded for a batch but never given one (no batch_id),
//     older than olderThan: marked failed, so their estimated cost no longer
//     counts against the day's budget, and their items released;
//   - items leased for longer than olderThan from now whose request isn't
//     in a sent batch (a long lease is only given with the batch): released.
//
// Released items lose the attempt their claim counted. It returns the
// requests closed and the items released.
func (s *Store) ReleaseStrandedBatch(ctx context.Context, olderThan time.Duration) (requests, items int64, err error) {
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var released int64
		if err := tx.QueryRow(ctx, `WITH r AS (
				UPDATE analysis.provider_requests SET status = 'failed', completed_at = now(),
					error = 'never sent: the process stopped or failed before its batch was submitted'
				WHERE lane = 'batch' AND status = 'submitted' AND batch_id IS NULL
				  AND created_at < now() - make_interval(secs => $1)
				RETURNING request_id),
			q AS (
				UPDATE analysis.analysis_queue q SET lease_until = NULL, request_id = NULL, attempts = greatest(q.attempts - 1, 0)
				FROM r WHERE q.request_id = r.request_id
				RETURNING 1)
			SELECT (SELECT count(*) FROM r), (SELECT count(*) FROM q)`, olderThan.Seconds()).Scan(&requests, &released); err != nil {
			return err
		}
		items += released
		tag, err := tx.Exec(ctx, `UPDATE analysis.analysis_queue q SET lease_until = NULL, request_id = NULL,
				attempts = greatest(q.attempts - 1, 0)
			WHERE q.lane = 'batch' AND q.lease_until > now() + make_interval(secs => $1)
			  AND NOT EXISTS (SELECT 1 FROM analysis.provider_requests r
			                  WHERE r.request_id = q.request_id AND r.batch_id IS NOT NULL AND r.status = 'submitted')`,
			olderThan.Seconds())
		if err != nil {
			return err
		}
		items += tag.RowsAffected()
		return nil
	})
	return requests, items, err
}

// FailRequest marks a request failed and releases its queue entries with a
// backoff; entries out of attempts go to the dead letters.
func (s *Store) FailRequest(ctx context.Context, id uuid.UUID, reason string, maxAttempts int) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE analysis.provider_requests SET status = 'failed', error = left($2, 500), completed_at = now()
			WHERE request_id = $1`, id, reason); err != nil {
			return err
		}
		return releaseTx(ctx, tx, id, nil, reason, maxAttempts)
	})
}

// releaseTx returns queue entries of a request (all, or only ids) to the
// queue with exponential backoff, or to the dead letters when out of
// attempts.
func releaseTx(ctx context.Context, tx pgx.Tx, req uuid.UUID, ids []string, reason string, maxAttempts int) error {
	filter := `request_id = $1`
	args := []any{req, reason, maxAttempts}
	if ids != nil {
		filter += ` AND content_id = ANY($4)`
		args = append(args, ids)
	}
	if _, err := tx.Exec(ctx, `
		WITH dead AS (
			DELETE FROM analysis.analysis_queue WHERE `+filter+` AND attempts >= $3
			RETURNING content_id, route, attempts)
		INSERT INTO analysis.dead_letters (content_id, route, attempts, error)
		SELECT content_id, route, attempts, left($2, 500) FROM dead
		ON CONFLICT (content_id, route) DO UPDATE SET attempts = EXCLUDED.attempts, error = EXCLUDED.error, failed_at = now()`,
		args...); err != nil {
		return fmt.Errorf("dead letters: %w", err)
	}
	_, err := tx.Exec(ctx, `UPDATE analysis.analysis_queue SET lease_until = NULL, request_id = NULL, last_error = left($2, 500),
		not_before = now() + make_interval(secs => least(3600, 30 * power(2, attempts)))
		WHERE `+filter+` AND ($3 > 0)`, args...)
	return err
}

// ReleaseUnsent returns claimed entries that were never sent (budget pause,
// provider unavailable) without counting an attempt.
func (s *Store) ReleaseUnsent(ctx context.Context, ids []string, route string, delay time.Duration) error {
	_, err := s.DB.Exec(ctx, `UPDATE analysis.analysis_queue SET lease_until = NULL, request_id = NULL,
		attempts = greatest(attempts - 1, 0), not_before = now() + make_interval(secs => $3)
		WHERE content_id = ANY($1) AND route = $2`, ids, route, delay.Seconds())
	return err
}

// UrgentWaiting counts the route's urgent entries no request carries yet, up
// to limit.
func (s *Store) UrgentWaiting(ctx context.Context, route string, limit int) (int, error) {
	var n int
	err := s.DB.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM analysis.analysis_queue
		WHERE lane = $1 AND route = $2 AND priority = $3 AND request_id IS NULL LIMIT $4) q`,
		core.LaneRealtime, route, core.PriorityUrgent, limit).Scan(&n)
	return n, err
}

// Enqueue adds queue entries (re-analysis, escalation, audit).
func (s *Store) Enqueue(ctx context.Context, items []core.Item, route, lane string, priority int, reason string) (int64, error) {
	if len(items) == 0 {
		return 0, nil
	}
	b := &pgx.Batch{}
	for _, it := range items {
		b.Queue(`INSERT INTO analysis.analysis_queue (content_id, route, created_at, thread_id, source_id, lane, priority, reason)
			VALUES ($1,$2,$3,NULLIF($4,''),$8,$5,$6,$7) ON CONFLICT (content_id, route) DO NOTHING`,
			it.ContentID, route, it.CreatedAt, it.ThreadID, lane, priority, reason, QueueSource(it, route))
	}
	br := s.DB.SendBatch(ctx, b)
	defer func() { _ = br.Close() }()
	var n int64
	for range items {
		tag, err := br.Exec()
		if err != nil {
			return n, err
		}
		n += tag.RowsAffected()
	}
	return n, nil
}

// QueueStats is the depth and oldest age of a lane and route. The age leaves
// history out: it may wait for days by design (analysis.history), and would
// hide how long the rest waits.
type QueueStats struct {
	Lane, Route string
	Depth       int64
	OldestAge   time.Duration
}

// Stats reports the queue per lane and route.
func (s *Store) Stats(ctx context.Context) ([]QueueStats, error) {
	rows, err := s.DB.Query(ctx, `SELECT lane, route, count(*), coalesce(extract(epoch FROM now() - min(enqueued_at) FILTER (WHERE priority < $1)), 0)
		FROM analysis.analysis_queue GROUP BY lane, route`, core.PriorityHistory)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QueueStats
	for rows.Next() {
		var q QueueStats
		var age float64
		if err := rows.Scan(&q.Lane, &q.Route, &q.Depth, &age); err != nil {
			return nil, err
		}
		q.OldestAge = time.Duration(math.Max(age, 0) * float64(time.Second))
		out = append(out, q)
	}
	return out, rows.Err()
}

// SpentSince is the spend recorded since t, as the budget counts it (see
// SpendByRoute), for one route or all ("").
func (s *Store) SpentSince(ctx context.Context, t time.Time, route string) (float64, error) {
	rs, err := s.SpendByRoute(ctx, t)
	if err != nil {
		return 0, err
	}
	var v float64
	for _, r := range rs {
		if route == "" || r.Route == route {
			v += r.Counted
		}
	}
	return v, nil
}

// RouteSpend is a route's spend since a time, as the budget counts it.
type RouteSpend struct {
	Route string
	// Done is the actual cost of answered requests. InFlight is the
	// expected cost of the Requests still in flight, InFlightMax their
	// worst case (each prefix missing the cache; est_cost_usd for
	// requests recorded before est_max_usd).
	Done, InFlight, InFlightMax float64
	Requests                    int64
	// Counted is what the budget counts: Done + InFlight. Worst is
	// Done + InFlightMax, the most the route's spend can come to once
	// every request in flight is answered (with output as expected).
	Counted, Worst float64
}

// SpendByRoute is the spend since t by route: actual cost where known,
// and requests still in flight at their expected cost (their worst case
// alongside). Failed requests (no answer) cost nothing. What a line of its
// own paid (Line) isn't in it: that has its own amounts (LineSpend).
func (s *Store) SpendByRoute(ctx context.Context, t time.Time) ([]RouteSpend, error) {
	rows, err := s.DB.Query(ctx, `SELECT route, coalesce(sum(cost_usd), 0)::float8,
			coalesce(sum(est_cost_usd) FILTER (WHERE cost_usd IS NULL), 0)::float8,
			coalesce(sum(coalesce(est_max_usd, est_cost_usd)) FILTER (WHERE cost_usd IS NULL), 0)::float8,
			count(*) FILTER (WHERE cost_usd IS NULL)
		FROM analysis.provider_requests
		WHERE created_at >= $1 AND status <> 'failed' AND NOT old_line AND NOT full_line
		GROUP BY route ORDER BY 1`, t)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RouteSpend
	for rows.Next() {
		var r RouteSpend
		if err := rows.Scan(&r.Route, &r.Done, &r.InFlight, &r.InFlightMax, &r.Requests); err != nil {
			return nil, err
		}
		r.Counted, r.Worst = r.Done+r.InFlight, r.Done+r.InFlightMax
		out = append(out, r)
	}
	return out, rows.Err()
}

// SpendByPlatform is a route's spend since t by platform code, counted as
// SpendByRoute counts it, for the routes whose requests carry items of one
// platform each (comments and posts): what line paid.
func (s *Store) SpendByPlatform(ctx context.Context, route string, t time.Time, line Line) (map[string]float64, error) {
	rows, err := s.DB.Query(ctx, `SELECT split_part(content_ids[1], ':', 1), coalesce(sum(coalesce(cost_usd, est_cost_usd)), 0)::float8
		FROM analysis.provider_requests
		WHERE created_at >= $1 AND route = $2 AND status <> 'failed' AND old_line = $3 AND full_line = $4 AND cardinality(content_ids) > 0
		GROUP BY 1`, t, route, line == LineOld, line == LineFull)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]float64{}
	for rows.Next() {
		var code string
		var usd float64
		if err := rows.Scan(&code, &usd); err != nil {
			return nil, err
		}
		out[code] = usd
	}
	return out, rows.Err()
}

// MediaSpendByPlatform is SpendByPlatform for the picture and video routes,
// whose requests name a file each, by the platform the file came from (its
// name, not its code).
func (s *Store) MediaSpendByPlatform(ctx context.Context, route string, t time.Time) (map[string]float64, error) {
	rows, err := s.DB.Query(ctx, `SELECT m.platform, coalesce(sum(coalesce(r.cost_usd, r.est_cost_usd)), 0)::float8
		FROM analysis.provider_requests r JOIN analysis.media_jobs m ON m.media_id = substr(r.content_ids[1], length('media:') + 1)
		WHERE r.created_at >= $1 AND r.route = $2 AND r.status <> 'failed'
		GROUP BY 1`, t, route)
	if err != nil {
		return nil, err
	}
	out := map[string]float64{}
	var platform string
	var usd float64
	_, err = pgx.ForEachRow(rows, []any{&platform, &usd}, func() error { out[platform] = usd; return nil })
	return out, err
}

// MinMeasuredRequests is the least number of answered requests a route
// needs since a time before RouteMeasures gives its measure.
const MinMeasuredRequests = 100

// RouteMeasure is what a route's answered requests cost in tokens, which
// the estimate prices new requests at.
type RouteMeasure struct {
	// Requests is how many were answered.
	Requests int64
	// OutPerItem is their output tokens per item.
	OutPerItem float64
	// CacheHit is the share of their cached prefix read from the cache
	// (cache-read tokens over cache-read and cache-write tokens), 0 when
	// none was recorded.
	CacheHit float64
	// BatchUSD and RealtimeUSD are what an item cost in each lane, 0 when
	// the lane answered none.
	BatchUSD, RealtimeUSD float64
}

// RouteMeasures is, by route, the measure of the requests answered since
// t, for routes with at least MinMeasuredRequests of them (routes with
// fewer are left out).
func (s *Store) RouteMeasures(ctx context.Context, t time.Time) (map[string]RouteMeasure, error) {
	rows, err := s.DB.Query(ctx, `SELECT route, count(*), sum(output_tokens)::float8 / sum(items),
			coalesce(sum(coalesce(cache_read_tokens, 0))::float8 /
				nullif(sum(coalesce(cache_read_tokens, 0) + coalesce(cache_write_tokens, 0)), 0), 0)::float8,
			coalesce(sum(cost_usd) FILTER (WHERE lane = 'batch') / sum(items) FILTER (WHERE lane = 'batch' AND cost_usd IS NOT NULL), 0)::float8,
			coalesce(sum(cost_usd) FILTER (WHERE lane = 'realtime') / sum(items) FILTER (WHERE lane = 'realtime' AND cost_usd IS NOT NULL), 0)::float8
		FROM analysis.provider_requests
		WHERE created_at >= $1 AND status = 'done' AND output_tokens IS NOT NULL AND items > 0
		GROUP BY route HAVING count(*) >= $2`, t, MinMeasuredRequests)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]RouteMeasure{}
	for rows.Next() {
		var route string
		var m RouteMeasure
		if err := rows.Scan(&route, &m.Requests, &m.OutPerItem, &m.CacheHit, &m.BatchUSD, &m.RealtimeUSD); err != nil {
			return nil, err
		}
		out[route] = m
	}
	return out, rows.Err()
}

// OpenBatch is a provider batch to poll.
type OpenBatch struct {
	ID, Provider, Model, Route string
	SubmittedAt                time.Time
}

// OpenBatchCount is how many provider batches of text are in progress.
func (s *Store) OpenBatchCount(ctx context.Context) (int64, error) {
	var n int64
	err := s.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.provider_batches WHERE status = 'in_progress'`).Scan(&n)
	return n, err
}

// ClaimOpenBatches leases batches still in progress for polling: those
// never checked first (oldest first), then those checked longest ago. A
// batch's lease_until, once past, is when it was last checked
// (BatchChecked) or last failed to collect (HoldBatch), so every open
// batch has its turn however many there are: on 12 Nov, a poll took the
// ten oldest each time, still running at the provider, and the newer
// batches that had ended were never checked.
func (s *Store) ClaimOpenBatches(ctx context.Context, limit int, lease time.Duration) ([]OpenBatch, error) {
	return s.claimBatches(ctx, "in_progress", limit, lease)
}

// claimBatches is ClaimOpenBatches for the batches of a status (one of this
// package's own words).
func (s *Store) claimBatches(ctx context.Context, status string, limit int, lease time.Duration) ([]OpenBatch, error) {
	rows, err := s.DB.Query(ctx, `
		WITH c AS (SELECT batch_id FROM analysis.provider_batches WHERE status = '`+status+`'
		           AND (lease_until IS NULL OR lease_until < now()) ORDER BY lease_until NULLS FIRST, submitted_at
		           LIMIT $1 FOR UPDATE SKIP LOCKED)
		UPDATE analysis.provider_batches b SET lease_until = now() + make_interval(secs => $2)
		FROM c WHERE b.batch_id = c.batch_id
		RETURNING b.batch_id, b.provider, b.model, b.route, b.submitted_at`, limit, lease.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OpenBatch
	for rows.Next() {
		var b OpenBatch
		if err := rows.Scan(&b.ID, &b.Provider, &b.Model, &b.Route, &b.SubmittedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// BatchInfo is a provider batch and the states of its requests here.
type BatchInfo struct {
	ID, Provider, Model, Route, Status string
	Requests                           int
	SubmittedAt                        time.Time
	EndedAt                            *time.Time
	// The batch's provider_requests by status.
	Submitted, Done, Failed int
}

// RecentBatches lists the batches still open and those submitted since t,
// oldest first.
func (s *Store) RecentBatches(ctx context.Context, since time.Time) ([]BatchInfo, error) {
	rows, err := s.DB.Query(ctx, `
		SELECT b.batch_id, b.provider, b.model, b.route, b.status, b.requests, b.submitted_at, b.ended_at,
			count(r.request_id) FILTER (WHERE r.status = 'submitted'),
			count(r.request_id) FILTER (WHERE r.status = 'done'),
			count(r.request_id) FILTER (WHERE r.status = 'failed')
		FROM analysis.provider_batches b LEFT JOIN analysis.provider_requests r ON r.batch_id = b.batch_id
		WHERE b.status IN ('in_progress', '`+mediaBatchOpen+`') OR b.submitted_at >= $1
		GROUP BY b.batch_id ORDER BY b.submitted_at`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BatchInfo
	for rows.Next() {
		var b BatchInfo
		if err := rows.Scan(&b.ID, &b.Provider, &b.Model, &b.Route, &b.Status, &b.Requests, &b.SubmittedAt, &b.EndedAt,
			&b.Submitted, &b.Done, &b.Failed); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// BatchChecked gives a batch still running back to the polls, behind the
// others: its lease ends now, which records when it was checked
// (ClaimOpenBatches takes the batches checked longest ago first).
func (s *Store) BatchChecked(ctx context.Context, id string) error {
	_, err := s.DB.Exec(ctx, `UPDATE analysis.provider_batches SET lease_until = now() WHERE batch_id = $1`, id)
	return err
}

// HoldBatch keeps a batch out of polls for d (its collection failed: it
// is tried again then, and the others are collected meanwhile).
func (s *Store) HoldBatch(ctx context.Context, id string, d time.Duration) error {
	_, err := s.DB.Exec(ctx, `UPDATE analysis.provider_batches SET lease_until = now() + make_interval(secs => $2) WHERE batch_id = $1`,
		id, d.Seconds())
	return err
}

// EndBatch marks a batch ended (or failed with a reason).
func (s *Store) EndBatch(ctx context.Context, id, status, reason string) error {
	_, err := s.DB.Exec(ctx, `UPDATE analysis.provider_batches SET status = $2, ended_at = now(), lease_until = NULL,
		last_error = NULLIF(left($3, 500), '') WHERE batch_id = $1`, id, status, reason)
	return err
}

// SentRequest is a recorded request with its items in prompt order.
type SentRequest struct {
	ID          uuid.UUID
	Route, Lane string
	Provider    string
	Model       string
	Fallback    bool
	Status      string
	ContentIDs  []string
	InputHashes [][]byte
	MediaSeen   []int16
}

// Request loads a recorded request.
func (s *Store) Request(ctx context.Context, id uuid.UUID) (*SentRequest, error) {
	r := &SentRequest{ID: id}
	err := s.DB.QueryRow(ctx, `SELECT route, lane, provider, model, fallback, status, content_ids, input_hashes, media_seen
		FROM analysis.provider_requests WHERE request_id = $1`, id).Scan(&r.Route, &r.Lane, &r.Provider, &r.Model, &r.Fallback,
		&r.Status, &r.ContentIDs, &r.InputHashes, &r.MediaSeen)
	if err != nil {
		return nil, err
	}
	return r, nil
}

// AbortRequests marks requests failed without counting an attempt (they
// were never processed: submission failed) and returns their items to the
// queue after delay.
func (s *Store) AbortRequests(ctx context.Context, ids []uuid.UUID, reason string, delay time.Duration) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE analysis.provider_requests SET status = 'failed', error = left($2, 500), completed_at = now()
			WHERE request_id = ANY($1) AND status = 'submitted'`, ids, reason); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE analysis.analysis_queue SET lease_until = NULL, request_id = NULL, last_error = left($2, 500),
			attempts = greatest(attempts - 1, 0), not_before = now() + make_interval(secs => $3) WHERE request_id = ANY($1)`,
			ids, reason, delay.Seconds())
		return err
	})
}

// StaleRequests lists requests of an ended batch that got no result.
func (s *Store) StaleRequests(ctx context.Context, batchID string) ([]uuid.UUID, error) {
	rows, err := s.DB.Query(ctx, `SELECT request_id FROM analysis.provider_requests WHERE batch_id = $1 AND status = 'submitted'`, batchID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// DeadLetterCount is the number of items given up after max attempts.
func (s *Store) DeadLetterCount(ctx context.Context) (int64, error) {
	var n int64
	err := s.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.dead_letters`).Scan(&n)
	return n, err
}

// PostsWaiting counts the posts among them, by their own index
// (analysis_queue_posts_idx). One that waits on two routes counts twice.
func (s *Store) PostsWaiting(ctx context.Context) (int64, error) {
	var n int64
	err := s.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.analysis_queue WHERE thread_id IS NULL OR thread_id = content_id`).Scan(&n)
	return n, err
}

// QueueDepth counts the items waiting for analysis (all lanes and routes).
func (s *Store) QueueDepth(ctx context.Context) (int64, error) {
	var n int64
	err := s.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.analysis_queue`).Scan(&n)
	return n, err
}
