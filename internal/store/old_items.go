package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// olderPlaces is how much further back in line an old item stands that was
// published before the part read first (OldFirst): the places are then
// core.OldPost to core.OldComment for that part, and the same three after
// them for the rest.
const olderPlaces = core.OldComment

// anyOld is above every place: a top-up takes old entries whatever theirs.
const anyOld = 2*olderPlaces + 1

// oldFrom is when the part of the old items read first begins (OldFirst);
// without one, the beginning of time: they all belong to it.
func (s *Store) oldFrom() time.Time {
	if s.OldFirst <= 0 {
		return time.Unix(0, 0)
	}
	return time.Now().Add(-s.OldFirst)
}

// oldPlace is an old item's place in line, 1 first.
func (s *Store) oldPlace(contentID string, published time.Time) int {
	place := core.OldOrder(contentID, s.commentShare())
	if published.Before(s.oldFrom()) {
		place += olderPlaces
	}
	return place
}

// commentShare is the comment sample's share (1 when unset: every comment is
// in it).
func (s *Store) commentShare() float64 {
	if s.CommentShare <= 0 {
		return 1
	}
	return s.CommentShare
}

// claimOld leases up to limit history entries (core.PriorityHistory) in the
// order of analysis.history.newest_first. First those published within
// OldFirst: every post, then the sample's comments, then the others; then
// the older ones in the same three steps; last the ones without a place yet
// (BackfillOldOrder). In each step the newest published go first and the
// platforms take turns, one entry each, so a platform with fewer leaves its
// part to the others. A step is claimed only once the ones before it have too
// few left to fill the limit.
func (s *Store) claimOld(ctx context.Context, lane, route string, codes []string, limit int, lease time.Duration) ([]Claimed, error) {
	return s.claimSteps(ctx, s.oldSteps(), lane, route, codes, limit, lease)
}

// OldSteps is how many steps the order of the old items has (claimOld).
const OldSteps = anyOld

// ClaimOldStep leases up to limit of the route's batch-lane history of one
// step of that order, 1 (first) to OldSteps, and nothing else. The context it
// returns narrows the round's top-ups to history as well.
func (s *Store) ClaimOldStep(ctx context.Context, route string, step, limit int, lease time.Duration) (context.Context, []Claimed, error) {
	ctx = oldOnly(ctx)
	codes, err := s.queuePlatforms(ctx, core.LaneBatch, route)
	if err != nil || len(codes) == 0 {
		return ctx, nil, err
	}
	cs, err := s.claimSteps(ctx, s.oldSteps()[step-1:step], core.LaneBatch, route, codes, limit, lease)
	return ctx, cs, err
}

// oldStep is a step of the order of old items: a place (core.OldPost to
// core.OldComment, core.OldUnknown) and when its items were published.
type oldStep struct {
	order       int
	since, till time.Time
}

func (s *Store) oldSteps() []oldStep {
	from, always := s.oldFrom(), time.Now().AddDate(100, 0, 0)
	return []oldStep{
		{core.OldPost, from, always}, {core.OldSample, from, always}, {core.OldComment, from, always},
		{core.OldPost, time.Time{}, from}, {core.OldSample, time.Time{}, from}, {core.OldComment, time.Time{}, from},
		{core.OldUnknown, time.Time{}, always},
	}
}

// claimSteps is claimOld for the given steps.
func (s *Store) claimSteps(ctx context.Context, steps []oldStep, lane, route string, codes []string, limit int, lease time.Duration) ([]Claimed, error) {
	var out []Claimed
	for _, step := range steps {
		rest := limit - len(out)
		if rest <= 0 {
			break
		}
		// Chosen first and locked after, so no more rows are locked than are
		// claimed: each platform is read for the whole limit.
		cs, err := s.claimRows(ctx, `
			WITH p AS MATERIALIZED (
				SELECT x.content_id, x.turn, x.created_at FROM unnest($3::text[]) AS p(code)
				CROSS JOIN LATERAL (
					SELECT y.content_id, y.created_at, row_number() OVER (ORDER BY y.created_at DESC, y.content_id) AS turn FROM (
						SELECT content_id, created_at FROM analysis.analysis_queue
						WHERE lane = 'batch' AND priority = 3 AND route = $2 AND old_order = $4
						  AND split_part(content_id, ':', 1) = p.code AND created_at >= $7 AND created_at < $8
						  AND not_before <= now() AND (lease_until IS NULL OR lease_until < now())
						ORDER BY created_at DESC
						LIMIT $5) y) x
				ORDER BY x.turn, x.created_at DESC, x.content_id
				LIMIT $5),
			c AS (
				SELECT q.content_id, q.route, p.turn FROM p JOIN analysis.analysis_queue q ON q.content_id = p.content_id AND q.route = $2
				WHERE q.lane = $1 AND q.priority = 3 AND q.not_before <= now() AND (q.lease_until IS NULL OR q.lease_until < now())
				FOR UPDATE OF q SKIP LOCKED),
			u AS (
				UPDATE analysis.analysis_queue q SET lease_until = now() + make_interval(secs => $6), attempts = q.attempts + 1
				FROM c WHERE q.content_id = c.content_id AND q.route = c.route
				RETURNING q.content_id, q.created_at, q.route, q.lane, q.priority, q.reason, q.attempts, q.last_error, c.turn)
			SELECT content_id, created_at, route, lane, priority, reason, attempts, coalesce(last_error, '') FROM u
			ORDER BY turn, created_at DESC, content_id`,
			lane, route, codes, step.order, rest, lease.Seconds(), step.since, step.till)
		if err != nil {
			return out, err
		}
		out = append(out, cs...)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return s.loadClaimed(ctx, out)
}

// ClaimFull leases up to limit old items of the set read in full
// (core.OldFull), the newest published first and the platforms taking turns,
// and nothing else. The context it returns narrows the round's top-ups to them
// as well.
func (s *Store) ClaimFull(ctx context.Context, route string, limit int, lease time.Duration) (context.Context, []Claimed, error) {
	ctx = fullOnly(oldOnly(ctx))
	codes, err := s.queuePlatforms(ctx, core.LaneBatch, route)
	if err != nil || len(codes) == 0 {
		return ctx, nil, err
	}
	cs, err := s.claimSteps(ctx, []oldStep{{core.OldFull, time.Time{}, time.Now().AddDate(100, 0, 0)}}, core.LaneBatch, route, codes, limit, lease)
	return ctx, cs, err
}

// OldWaiting are a platform's old posts and comments not sent yet, by kind;
// Unknown have no place in line yet (BackfillOldOrder). First are those of
// them in the part read first (OldFirst). Full are apart from all these: they
// wait for the money of the set read in full.
type OldWaiting struct {
	Posts, Sample, Comments, Unknown, First, Full int64
}

// OldWaiting counts the old entries (history) no request carries, by
// platform, whose stored name name gives for an ID's code. Read-only.
func (s *Store) OldWaiting(ctx context.Context, name func(code string) string) (map[string]OldWaiting, error) {
	rows, err := s.DB.Query(ctx, `SELECT split_part(content_id, ':', 1), count(*) FILTER (WHERE old_order = 1), count(*) FILTER (WHERE old_order = 2),
			count(*) FILTER (WHERE old_order = 3), count(*) FILTER (WHERE old_order = 0), count(*) FILTER (WHERE created_at >= $1 AND old_order < 9),
			count(*) FILTER (WHERE old_order = 9)
		FROM analysis.analysis_queue WHERE lane = 'batch' AND priority = 3 AND request_id IS NULL GROUP BY 1`, s.oldFrom())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]OldWaiting{}
	for rows.Next() {
		var code string
		var w OldWaiting
		if err := rows.Scan(&code, &w.Posts, &w.Sample, &w.Comments, &w.Unknown, &w.First, &w.Full); err != nil {
			return nil, err
		}
		out[name(code)] = w
	}
	return out, rows.Err()
}

// BackfillOldOrder is the backfill that gives the old entries queued before
// migration 00067 their place in the order (analysis_queue.old_order).
const BackfillOldOrder = "queue-old-order"

// lockOldOrder keeps two replicas from running a pass of it at once.
const lockOldOrder = 4200120

// BackfillOldOrderPass reads the next rows old entries without a place, in
// content-ID order from where the last pass stopped, and gives each its own
// (core.OldOrder). It reports whether the backfill has reached the end: a
// pass reads fewer than rows. If another replica holds the pass, it does
// nothing.
func (s *Store) BackfillOldOrderPass(ctx context.Context, rows int) (done bool, err error) {
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		cursor, finished, locked, err := startBackfillPass(ctx, tx, BackfillOldOrder, lockOldOrder)
		if err != nil || !locked || finished {
			done = finished
			return err
		}
		r, err := tx.Query(ctx, `SELECT content_id FROM analysis.analysis_queue
			WHERE content_id > $1 AND priority = $2 AND old_order = $3 ORDER BY content_id LIMIT $4`,
			cursor, core.PriorityHistory, core.OldUnknown, rows)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(r, pgx.RowTo[string])
		if err != nil {
			return err
		}
		order := make([]int, len(ids))
		for i, id := range ids {
			order[i] = core.OldOrder(id, s.commentShare())
		}
		var updated int64
		if len(ids) > 0 {
			cursor = ids[len(ids)-1]
			// An entry another transaction holds right now is passed over: it
			// stays without a place, and is claimed last if it waits again.
			tag, err := tx.Exec(ctx, `
				WITH k AS (
					SELECT q.content_id, q.route, v.n FROM unnest($1::text[], $2::int[]) AS v(id, n)
					JOIN analysis.analysis_queue q ON q.content_id = v.id
					WHERE q.priority = $3 AND q.old_order = $4 FOR UPDATE OF q SKIP LOCKED)
				UPDATE analysis.analysis_queue q SET old_order = k.n FROM k WHERE q.content_id = k.content_id AND q.route = k.route`,
				ids, order, core.PriorityHistory, core.OldUnknown)
			if err != nil {
				return err
			}
			updated = tag.RowsAffected()
		}
		done = len(ids) < rows
		return endBackfillPass(ctx, tx, BackfillOldOrder, cursor, int64(len(ids)), updated, done)
	})
	return done, err
}
