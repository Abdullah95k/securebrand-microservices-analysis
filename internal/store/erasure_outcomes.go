package store

import (
	"context"
	"encoding/hex"
	"fmt"
	"time"

	lifecyclev1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/lifecycle/v1"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// Each personal-data erasure is answered on lifecycle.erasure_outcomes.v1
// (contracts v1.15.0): done, nothing held, or refused with a class. The
// portal shows our staff from it that a person's data is gone, so it is sent
// only once that is true, never while requests are only recorded: no answer
// always means "not yet". After the erasure's transaction these still have to
// finish:
//   - the rollups of the days it touched (they name accounts as sources),
//     the face records and the account's location that went out before: other
//     jobs do these, and each has a row in analysis.erasure_waits until then;
//   - the face crops queued for deletion from the bucket;
//   - the outbox: everything queued to be published until all that was done.
//
// An answer never names the subject or its replacement. It goes through the
// outbox, so one Kafka doesn't take is tried again until it goes out.

// OutcomeService is our name in the answers and their keys
// ("<request_id>:analysis").
const OutcomeService = "analysis"

// What an erasure waits for (analysis.erasure_waits.kind).
const (
	waitDay      = "day"
	waitFace     = "face"
	waitLocation = "location"
)

// Answers to an erasure, as kept in analysis.erasures.answer and counted.
const (
	ErasureAnswerDone    = "done"
	ErasureAnswerNothing = "nothing_held"
	ErasureAnswerRefused = "refused_" // and the refusal
)

// ErasureAnswers are all of them.
var ErasureAnswers = []string{ErasureAnswerDone, ErasureAnswerNothing, ErasureAnswerRefused + core.ErasureInvalid,
	ErasureAnswerRefused + core.ErasureReplacementTaken}

// holdPublishers waits for a round of the face and location publish jobs
// under way to finish, and keeps new ones out until tx ends: a round that
// read the subject's rows before they were erased must not publish them
// after.
func holdPublishers(ctx context.Context, tx pgx.Tx) error {
	for _, job := range []string{"analysis.face_publish", "analysis.location_publish"} {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, job); err != nil {
			return fmt.Errorf("erasure: %s: %w", job, err)
		}
	}
	return nil
}

// recordWaits keeps what other jobs still have to finish for the erasure tx
// applies: the days it marked, the face records it queued that went out
// before, and the location of each account erased (ids) if one went out.
func (s *Store) recordWaits(ctx context.Context, tx pgx.Tx, requestID string, ids []string) error {
	hashes := make([]string, len(ids))
	for i, id := range ids {
		hashes[i] = hex.EncodeToString(s.SubjectHash(id))
	}
	for _, q := range []struct {
		kind, sql string
		args      []any
	}{
		{waitDay, `SELECT to_char(day, 'YYYY-MM-DD') FROM analysis.rollup_dirty WHERE marked_at = now()`, nil},
		{waitFace, `SELECT DISTINCT q.topic || ':' || q.key FROM analysis.face_publish_queue q
			JOIN analysis.face_published p ON p.topic = q.topic
				AND p.key = CASE WHEN q.topic = 'media' AND q.key NOT LIKE '%:%' THEN 'fb:media:' || q.key ELSE q.key END
			WHERE q.queued_at = now() AND p.hash IS NOT NULL`, nil},
		{waitLocation, `SELECT k.hash FROM unnest($3::text[], $4::text[]) AS k(hash, id)
			JOIN analysis.location_published l ON l.account_id = k.id AND l.hash IS NOT NULL`, []any{hashes, ids}},
	} {
		if _, err := tx.Exec(ctx, `INSERT INTO analysis.erasure_waits (request_id, kind, ref) SELECT $1, $2, x.ref FROM (`+q.sql+`) AS x(ref)`,
			append([]any{requestID, q.kind}, q.args...)...); err != nil {
			return fmt.Errorf("erasure waits: %s: %w", q.kind, err)
		}
	}
	return nil
}

// erasureWaits are the waits of one kind, by what they wait for. A job reads
// them before the rows it works from, and settles those it finished: a wait
// recorded meanwhile stays for its next round.
func erasureWaits(ctx context.Context, tx pgx.Tx, kind string) (map[string][]int64, error) {
	rows, err := tx.Query(ctx, `SELECT id, ref FROM analysis.erasure_waits WHERE kind = $1`, kind)
	if err != nil {
		return nil, fmt.Errorf("erasure waits: %w", err)
	}
	out := map[string][]int64{}
	var id int64
	var ref string
	if _, err := pgx.ForEachRow(rows, []any{&id, &ref}, func() error {
		out[ref] = append(out[ref], id)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("erasure waits: %w", err)
	}
	return out, nil
}

// settleWaits removes the waits a job finished.
func settleWaits(ctx context.Context, tx pgx.Tx, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `DELETE FROM analysis.erasure_waits WHERE id = ANY($1)`, ids); err != nil {
		return fmt.Errorf("erasure waits: %w", err)
	}
	return nil
}

// RefuseInvalidErasure keeps that a lifecycle.erasure.v1 record can't be
// applied because it fails the contract's checks, to be answered in apply
// mode. e carries no subject's ID. A valid request kept or applied under the
// same request ID stays as it is.
func (s *Store) RefuseInvalidErasure(ctx context.Context, e core.PersonalErasure) error {
	if s.ErasureMode == config.ErasureOff {
		return nil
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var valid bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.erasures WHERE request_id = $1 AND refusal IS NULL)`,
			e.RequestID).Scan(&valid); err != nil || valid {
			return err
		}
		return refuseErasure(ctx, tx, e, core.ErasureInvalid)
	})
}

// refuseErasure keeps a request as refused: it isn't tried again, and none
// of its subject's IDs is kept.
func refuseErasure(ctx context.Context, tx pgx.Tx, e core.PersonalErasure, reason string) error {
	_, err := tx.Exec(ctx, `INSERT INTO analysis.erasures (request_id, subject, mode, stats, event_id, platform, order_ref, received_at, refusal)
		VALUES ($1, $2, 'refused', '{}', $3, $4, $5, now(), $6)
		ON CONFLICT (request_id) DO UPDATE SET subject = EXCLUDED.subject, subject_key = NULL, mode = 'refused', event_id = EXCLUDED.event_id,
			platform = EXCLUDED.platform, replacement_id = NULL, done_at = NULL, refusal = EXCLUDED.refusal, outbox_mark = NULL, answered_at = NULL,
			subject_handle_sha256 = NULL`,
		e.RequestID, e.Subject, nilIfEmpty(e.EventID), nilIfEmpty(e.Platform), nilIfEmpty(e.OrderRef), reason)
	if err != nil {
		return fmt.Errorf("refuse erasure %s: %w", e.RequestID, err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM analysis.erasure_ids WHERE request_id = $1`, e.RequestID); err != nil {
		return fmt.Errorf("refuse erasure %s: %w", e.RequestID, err)
	}
	return nil
}

// unanswered are the requests whose answer isn't queued yet: applied or
// refused.
const unanswered = `answered_at IS NULL AND subject IN ('account', 'person') AND (done_at IS NOT NULL OR refusal IS NOT NULL)`

// AnswerErasures queues the answers of up to limit requests, oldest first:
// of the refused ones at once, of the applied ones once everything they wait
// for is finished and has gone out (above). It returns how many were
// answered, by answer. One pod at a time (an advisory lock). Only apply mode
// calls it.
func (s *Store) AnswerErasures(ctx context.Context, limit int) (map[string]int, error) {
	out := map[string]int{}
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtext('analysis.erasure_answers'))`).Scan(&ok); err != nil || !ok {
			return err
		}
		// Locked first, on their own, so that the checks below see
		// everything a pass that just ended left to wait for.
		rows, err := tx.Query(ctx, `SELECT request_id FROM analysis.erasures WHERE `+unanswered+`
			ORDER BY received_at LIMIT $1 FOR UPDATE SKIP LOCKED`, limit)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || len(ids) == 0 {
			return err
		}
		// All else finished: what was published again because of it is in the
		// outbox by now, or already out.
		if _, err := tx.Exec(ctx, `UPDATE analysis.erasures e SET outbox_mark = (SELECT coalesce(max(id), 0) FROM analysis.outbox)
			WHERE e.request_id = ANY($1) AND e.refusal IS NULL AND e.outbox_mark IS NULL
				AND NOT EXISTS (SELECT 1 FROM analysis.erasure_waits w WHERE w.request_id = e.request_id)
				AND NOT EXISTS (SELECT 1 FROM analysis.erasure_ids i WHERE i.request_id = e.request_id)
				AND NOT EXISTS (SELECT 1 FROM analysis.face_crop_deletes c WHERE c.queued_at <= e.applied_at)`, ids); err != nil {
			return err
		}
		// Other requests' answers don't hold one back.
		rows, err = tx.Query(ctx, `SELECT request_id, subject, coalesce(platform, ''), found, coalesce(refusal, ''), answers + 1, now()
			FROM analysis.erasures e
			WHERE request_id = ANY($1) AND (refusal IS NOT NULL OR outbox_mark IS NOT NULL
				AND NOT EXISTS (SELECT 1 FROM analysis.outbox o WHERE o.id <= e.outbox_mark AND o.topic <> $2))
			ORDER BY received_at`, ids, topics.LifecycleErasureOutcomes)
		if err != nil {
			return err
		}
		type row struct {
			RequestID, Subject, Platform string
			Found                        bool
			Refusal                      string
			N                            int
			At                           time.Time
		}
		ready, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
		if err != nil {
			return err
		}
		for _, r := range ready {
			if core.NamesSubject(r.RequestID) {
				continue // never sent: it stays counted as waiting
			}
			answer := ErasureAnswerNothing
			switch {
			case r.Refusal != "":
				answer = ErasureAnswerRefused + r.Refusal
			case r.Found:
				answer = ErasureAnswerDone
			}
			key := r.RequestID + ":" + OutcomeService
			msg := erasureOutcome(r.Subject, r.Platform, answer)
			msg.EventId, msg.RequestId, msg.FinishedAt = fmt.Sprintf("%s:%d", key, r.N), r.RequestID, timestamppb.New(r.At)
			if err := outbox(ctx, tx, topics.LifecycleErasureOutcomes, key, msg); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE analysis.erasures SET answer = $2, answers = $3, answered_at = $4 WHERE request_id = $1`,
				r.RequestID, answer, r.N, r.At); err != nil {
				return err
			}
			out[answer]++
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("answer erasures: %w", err)
	}
	return out, nil
}

// erasureOutcome is the contract's answer, without its IDs and time.
func erasureOutcome(subject, platform, answer string) *lifecyclev1.ErasureOutcome {
	m := &lifecyclev1.ErasureOutcome{Service: OutcomeService}
	switch subject {
	case core.ErasureAccount:
		m.SubjectType, m.Platform = lifecyclev1.SubjectType_SUBJECT_TYPE_ACCOUNT, platform
	case core.ErasurePerson:
		m.SubjectType = lifecyclev1.SubjectType_SUBJECT_TYPE_PERSON
	}
	switch answer {
	case ErasureAnswerDone:
		m.Result = lifecyclev1.ErasureResult_ERASURE_RESULT_DONE
	case ErasureAnswerNothing:
		m.Result = lifecyclev1.ErasureResult_ERASURE_RESULT_NOTHING_HELD
	case ErasureAnswerRefused + core.ErasureInvalid:
		m.Result, m.Reason = lifecyclev1.ErasureResult_ERASURE_RESULT_REFUSED, lifecyclev1.ErasureRefusal_ERASURE_REFUSAL_INVALID
	case ErasureAnswerRefused + core.ErasureReplacementTaken:
		m.Result, m.Reason = lifecyclev1.ErasureResult_ERASURE_RESULT_REFUSED, lifecyclev1.ErasureRefusal_ERASURE_REFUSAL_REPLACEMENT_TAKEN
	}
	return m
}

// UnansweredErasures counts the requests applied or refused whose answer
// hasn't gone out: something they wait for isn't finished, or Kafka hasn't
// taken the answer.
func (s *Store) UnansweredErasures(ctx context.Context) (int, error) {
	var n int
	err := s.DB.QueryRow(ctx, `SELECT (SELECT count(*) FROM analysis.erasures WHERE `+unanswered+`)
		+ (SELECT count(*) FROM analysis.outbox WHERE topic = $1)`, topics.LifecycleErasureOutcomes).Scan(&n)
	return n, err
}
