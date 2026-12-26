package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/adapter"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// Erase handles an fb.erasure.v1 event. Owner D-098: these are recorded,
// never applied. In "record" and "apply" modes (and an unset or unknown
// one) the request is stored, deleting nothing; "off" ignores it. Personal
// data is erased from lifecycle.erasure.v1 requests (ErasePersonal).
func (s *Store) Erase(ctx context.Context, e core.Erasure, _ string) (map[string]int64, error) {
	if s.ErasureMode == config.ErasureOff {
		return map[string]int64{"ignored": 1}, nil
	}
	_, err := s.DB.Exec(ctx, `INSERT INTO analysis.erasures (request_id, subject, subject_key, mode, stats)
		VALUES ($1, $2, $3, 'record', '{"recorded": 1}') ON CONFLICT (request_id) DO NOTHING`,
		e.RequestID, e.Subject, adapter.SubjectKey(&e))
	return map[string]int64{"recorded": 1}, err
}

// RecordedErasure is an erasure request received.
type RecordedErasure struct {
	RequestID, Subject, SubjectKey, Mode string
	ReceivedAt                           time.Time
	Done                                 bool
	// Refusal is why it can't be applied (core.ErasureInvalid...), and Answer
	// the last answer queued (ErasureAnswerDone...); "" when there is none, or
	// a later pass is still to be answered.
	Refusal, Answer string
}

// RecordedErasures lists the erasure requests received, newest first.
func (s *Store) RecordedErasures(ctx context.Context, limit int) ([]RecordedErasure, error) {
	rows, err := s.DB.Query(ctx, `SELECT request_id, subject, coalesce(subject_key, ''), mode, received_at, done_at IS NOT NULL,
			coalesce(refusal, ''), CASE WHEN answered_at IS NOT NULL THEN coalesce(answer, '') ELSE '' END
		FROM analysis.erasures ORDER BY received_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RecordedErasure
	for rows.Next() {
		var r RecordedErasure
		if err := rows.Scan(&r.RequestID, &r.Subject, &r.SubjectKey, &r.Mode, &r.ReceivedAt, &r.Done, &r.Refusal, &r.Answer); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RecordedErasure reads one erasure request by its ID.
func (s *Store) RecordedErasure(ctx context.Context, requestID string) (RecordedErasure, error) {
	r := RecordedErasure{RequestID: requestID}
	err := s.DB.QueryRow(ctx, `SELECT subject, mode, received_at, done_at IS NOT NULL FROM analysis.erasures WHERE request_id = $1`,
		requestID).Scan(&r.Subject, &r.Mode, &r.ReceivedAt, &r.Done)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, fmt.Errorf("no erasure request %q", requestID)
	}
	return r, err
}

// ackPendingMedia acknowledges and closes pending media jobs matching where.
func (s *Store) ackPendingMedia(ctx context.Context, tx pgx.Tx, where string, arg any, consumer string) error {
	rows, err := tx.Query(ctx, `UPDATE analysis.media_jobs SET state = 'skipped', last_error = 'erased', done_at = now(), lease_until = NULL,
			batch_request = NULL, batch_context = NULL
		WHERE state = 'pending' AND `+where+` RETURNING media_id, ack_format`, arg)
	if err != nil {
		return err
	}
	var jobs []core.MediaJob
	for rows.Next() {
		var j core.MediaJob
		if err := rows.Scan(&j.MediaID, &j.AckFormat); err != nil {
			rows.Close()
			return err
		}
		jobs = append(jobs, j)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range jobs {
		if err := ackTx(ctx, tx, &jobs[i], consumer, "skipped", "erased_subject", "erased subject"); err != nil {
			return err
		}
	}
	return nil
}
