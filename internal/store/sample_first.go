package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// The order of waiting comments with analysis.comments.sample_first: in each
// round the sample (one in ten of all, the only comments that stand for the
// rest) goes first, then the others always read, and behind them the top
// comments with few likes. Which comments are read stays the same.

type onlyNeededKey struct{}

// OnlyNeeded marks a round's context so its top-ups leave the top comments that
// wait behind the others (SetLowTopsBack) alone: while there is money only for
// those before them, they would take part of it.
func OnlyNeeded(ctx context.Context) context.Context {
	return context.WithValue(ctx, onlyNeededKey{}, true)
}

func onlyNeeded(ctx context.Context) bool {
	only, _ := ctx.Value(onlyNeededKey{}).(bool)
	return only
}

// claimWithSample is claimShared with the sample's comments first: up to
// SampleFirst of limit, then the other live ones, then more of the sample, and
// what is left as claimShared gives it.
func (s *Store) claimWithSample(ctx context.Context, lane, route string, limit int, lease, recent time.Duration) ([]Claimed, error) {
	out, err := s.claimSample(ctx, lane, route, int(float64(limit)*min(s.SampleFirst, 1)), lease, recent)
	if err != nil {
		return out, err
	}
	for _, claim := range []func(rest int) ([]Claimed, error){
		func(rest int) ([]Claimed, error) {
			return s.claimShared(LiveOnly(ctx), lane, route, rest, lease, recent)
		},
		func(rest int) ([]Claimed, error) { return s.claimSample(ctx, lane, route, rest, lease, recent) },
		func(rest int) ([]Claimed, error) {
			if maxPriority(ctx) < core.PriorityBackground {
				return nil, nil
			}
			return s.claimShared(ctx, lane, route, rest, lease, recent)
		},
	} {
		if len(out) >= limit {
			break
		}
		more, err := claim(limit - len(out))
		out = append(out, more...)
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

// sampleWaiting are the comments of the sample (core.OldOrder) of a lane ($1)
// and route ($2) free to claim, whatever else they are read for. Its first
// line stands as in analysis_queue_sample_idx, so that index is used.
const sampleWaiting = `q.priority IN (1, 2) AND q.old_order = 2
			  AND q.lane = $1 AND q.route = $2 AND q.not_before <= now() AND (q.lease_until IS NULL OR q.lease_until < now())
			  AND q.created_at >= $5 AND q.enqueued_at >= $5`

// claimSample leases up to limit waiting comments of the sample published
// within recent (0: all of them), the platforms taking turns, each one's
// longest waiting first.
func (s *Store) claimSample(ctx context.Context, lane, route string, limit int, lease, recent time.Duration) ([]Claimed, error) {
	if limit <= 0 {
		return nil, nil
	}
	codes, err := s.queuePlatforms(ctx, lane, route)
	if err != nil || len(codes) == 0 {
		return nil, err
	}
	var cutoff time.Time
	if recent > 0 {
		cutoff = time.Now().Add(-recent)
	}
	cs, err := s.claimRows(ctx, `
		WITH w AS (
			SELECT y.content_id, y.route, y.enqueued_at, row_number() OVER (PARTITION BY p.code ORDER BY y.enqueued_at, y.content_id) AS turn
			FROM unnest($6::text[]) AS p(code) CROSS JOIN LATERAL (
				SELECT q.content_id, q.route, q.enqueued_at FROM analysis.analysis_queue q
				WHERE `+sampleWaiting+` AND split_part(q.content_id, ':', 1) = p.code
				ORDER BY q.enqueued_at LIMIT $3) y),
		c AS (
			SELECT q.content_id, q.route FROM w JOIN analysis.analysis_queue q ON q.content_id = w.content_id AND q.route = w.route
			WHERE `+sampleWaiting+`
			ORDER BY w.turn, w.enqueued_at
			LIMIT $3 FOR UPDATE OF q SKIP LOCKED),
		u AS (
			UPDATE analysis.analysis_queue q SET lease_until = now() + make_interval(secs => $4), attempts = q.attempts + 1
			FROM c WHERE q.content_id = c.content_id AND q.route = c.route
			RETURNING q.content_id, q.created_at, q.route, q.lane, q.priority, q.reason, q.attempts, q.enqueued_at, q.last_error)
		SELECT content_id, created_at, route, lane, priority, reason, attempts, coalesce(last_error, '') FROM u
		ORDER BY enqueued_at, content_id`,
		lane, route, limit, lease.Seconds(), cutoff, codes)
	if err != nil || len(cs) == 0 {
		return nil, err
	}
	for i := range cs {
		cs[i].Sample = true
	}
	return s.loadClaimed(ctx, cs)
}

// lowTopsAtOnce is how many top comments one statement of SetLowTopsBack puts
// behind the others.
const lowTopsAtOnce = 20000

// SetLowTopsBack puts the waiting top comments whose score is under TopLater
// behind everything else new, at the sample's priority, and returns how many.
// Those of the sample stay: they go first. One that climbs comes forward again
// with its post's next ranking (topsForward).
func (s *Store) SetLowTopsBack(ctx context.Context, route string) (int, error) {
	if s.TopLater <= 0 || s.SampleFirst <= 0 {
		return 0, nil
	}
	n := 0
	for {
		var tag pgconn.CommandTag
		err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
			// One look for each waiting comment, never the whole ranking.
			if _, err := tx.Exec(ctx, byIndexOnly); err != nil {
				return err
			}
			var err error
			tag, err = tx.Exec(ctx, `WITH w AS (
					SELECT q.content_id, q.route FROM analysis.analysis_queue q
					JOIN analysis.comment_ranks r ON r.content_id = q.content_id AND r.score < $3
					JOIN analysis.content_items c ON c.created_at = q.created_at AND c.content_id = q.content_id AND c.read_reason = $4
					WHERE q.lane = $1 AND q.route = $2 AND q.priority = $5 AND q.old_order <> $7 AND q.request_id IS NULL
					  AND (q.lease_until IS NULL OR q.lease_until < now())
					LIMIT $8 FOR UPDATE OF q SKIP LOCKED)
				UPDATE analysis.analysis_queue q SET priority = $6 FROM w WHERE q.content_id = w.content_id AND q.route = w.route`,
				core.LaneBatch, route, s.TopLater, core.ReadTop, core.PriorityNormal, core.PriorityBackground, core.OldSample, lowTopsAtOnce)
			return err
		})
		if err != nil {
			return n, err
		}
		n += int(tag.RowsAffected())
		if tag.RowsAffected() < lowTopsAtOnce {
			return n, nil
		}
	}
}

// topsForward brings those of these waiting top comments forward again that
// have TopLater's score by now.
func (s *Store) topsForward(ctx context.Context, tx pgx.Tx, ids []string) (int, error) {
	if s.TopLater <= 0 || s.SampleFirst <= 0 {
		return 0, nil
	}
	tag, err := tx.Exec(ctx, `WITH w AS (
			SELECT q.content_id, q.route FROM analysis.analysis_queue q
			JOIN analysis.comment_ranks r ON r.content_id = q.content_id AND r.score >= $2
			WHERE q.content_id = ANY($1) AND q.lane = $3 AND q.priority = $4 AND q.request_id IS NULL
			FOR UPDATE OF q SKIP LOCKED)
		UPDATE analysis.analysis_queue q SET priority = $5 FROM w WHERE q.content_id = w.content_id AND q.route = w.route`,
		ids, s.TopLater, core.LaneBatch, core.PriorityBackground, core.PriorityNormal)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}
