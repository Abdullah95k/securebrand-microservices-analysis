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

// DeletesOnErasure reports whether a collector's redaction deletes the
// item's text: only in "apply" mode.
func (s *Store) DeletesOnErasure() bool { return s.ErasureMode == config.ErasureApply }

// RecordedErasure is an erasure request stored by "record" mode.
type RecordedErasure struct {
	RequestID, Subject, SubjectKey, Mode string
	ReceivedAt                           time.Time
	Done                                 bool
}

// RecordedErasures lists the erasure requests received, newest first.
func (s *Store) RecordedErasures(ctx context.Context, limit int) ([]RecordedErasure, error) {
	rows, err := s.DB.Query(ctx, `SELECT request_id, subject, coalesce(subject_key, ''), mode, received_at, done_at IS NOT NULL
		FROM analysis.erasures ORDER BY received_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RecordedErasure
	for rows.Next() {
		var r RecordedErasure
		if err := rows.Scan(&r.RequestID, &r.Subject, &r.SubjectKey, &r.Mode, &r.ReceivedAt, &r.Done); err != nil {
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

// eraseItems removes the analysis data of items. With keepRow the content
// row stays, redacted (text and author removed); otherwise it is deleted.
// Affected rollup days are marked dirty.
func eraseItems(ctx context.Context, tx pgx.Tx, s *Store, keys []itemKey, keepRow bool) (map[string]int64, error) {
	stats := map[string]int64{}
	if len(keys) == 0 {
		return stats, nil
	}
	ats := make([]time.Time, len(keys))
	ids := make([]string, len(keys))
	days := map[time.Time]bool{}
	for i, k := range keys {
		ats[i], ids[i] = k.createdAt, k.contentID
		days[s.Day(k.createdAt)] = true
	}
	using := `USING (SELECT * FROM unnest($1::timestamptz[], $2::text[]) AS k(created_at, content_id)) k
		WHERE t.created_at = k.created_at AND t.content_id = k.content_id`
	for _, q := range []struct{ name, sql string }{
		{"mentions", `DELETE FROM analysis.entity_mentions t ` + using},
		{"analyses", `DELETE FROM analysis.analyses t ` + using},
	} {
		tag, err := tx.Exec(ctx, q.sql, ats, ids)
		if err != nil {
			return nil, fmt.Errorf("erase %s: %w", q.name, err)
		}
		stats[q.name] = tag.RowsAffected()
	}
	// Their vectors, when the embeddings table exists (it needs pgvector),
	// and their places in the embed queue.
	var hasEmbeddings bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('analysis.embeddings') IS NOT NULL`).Scan(&hasEmbeddings); err != nil {
		return nil, err
	}
	if hasEmbeddings {
		tag, err := tx.Exec(ctx, `DELETE FROM analysis.embeddings WHERE content_id = ANY($1)`, ids)
		if err != nil {
			return nil, fmt.Errorf("erase embeddings: %w", err)
		}
		stats["embeddings"] = tag.RowsAffected()
	}
	if _, err := tx.Exec(ctx, `DELETE FROM analysis.embed_queue WHERE content_id = ANY($1)`, ids); err != nil {
		return nil, fmt.Errorf("erase embed queue: %w", err)
	}
	// A comment read after it was held: its held copy and its counts.
	if _, err := tx.Exec(ctx, `DELETE FROM analysis.comment_holds WHERE content_id = ANY($1)`, ids); err != nil {
		return nil, fmt.Errorf("erase held comments: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM analysis.comment_ranks WHERE content_id = ANY($1)`, ids); err != nil {
		return nil, fmt.Errorf("erase comment counts: %w", err)
	}
	var tag interface{ RowsAffected() int64 }
	var err error
	if keepRow {
		tag, err = tx.Exec(ctx, `UPDATE analysis.content_items t SET text = NULL, tag_spans = NULL, author_key = NULL, author_id = NULL,
			hashtags = NULL, media_ids = NULL, status = 'redacted' FROM unnest($1::timestamptz[], $2::text[]) AS k(created_at, content_id)
			WHERE t.created_at = k.created_at AND t.content_id = k.content_id`, ats, ids)
	} else {
		tag, err = tx.Exec(ctx, `DELETE FROM analysis.content_items t `+using, ats, ids)
	}
	if err != nil {
		return nil, fmt.Errorf("erase items: %w", err)
	}
	stats["items"] = tag.RowsAffected()
	if keepRow {
		_, err = tx.Exec(ctx, `UPDATE analysis.content_index SET state = 'redacted', analyzed_hash = NULL, analyzed_route = NULL,
			updated_at = now() WHERE content_id = ANY($1)`, ids)
	} else {
		_, err = tx.Exec(ctx, `DELETE FROM analysis.content_index WHERE content_id = ANY($1)`, ids)
	}
	if err != nil {
		return nil, err
	}
	qtag, err := tx.Exec(ctx, `DELETE FROM analysis.analysis_queue WHERE content_id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	stats["queued"] = qtag.RowsAffected()
	if _, err := tx.Exec(ctx, `DELETE FROM analysis.dead_letters WHERE content_id = ANY($1)`, ids); err != nil {
		return nil, err
	}
	for d := range days {
		if _, err := tx.Exec(ctx, `INSERT INTO analysis.rollup_dirty (day) VALUES ($1) ON CONFLICT (day) DO UPDATE SET marked_at = now()`, d); err != nil {
			return nil, err
		}
	}
	return stats, nil
}

// ackPendingMedia acknowledges and closes pending media jobs matching where.
func (s *Store) ackPendingMedia(ctx context.Context, tx pgx.Tx, where string, arg any, consumer string) error {
	rows, err := tx.Query(ctx, `UPDATE analysis.media_jobs SET state = 'skipped', last_error = 'erased', done_at = now(), lease_until = NULL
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
