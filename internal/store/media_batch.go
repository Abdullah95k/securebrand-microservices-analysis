package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// mediaBatchOpen is the status of a batch of pictures in progress. The text
// lanes' is 'in_progress', and their polls, also those of versions before
// this one, take only that.
const mediaBatchOpen = "media_open"

// mediaInBatch is true for a file whose picture is in a batch, sent or being
// filled: it waits for an answer, not for its turn.
const mediaInBatch = `(batch_request IS NOT NULL AND lease_until IS NOT NULL AND lease_until > now())`

// MediaBatchContext is what a picture's result needs from when its request
// was made: kept with the job until the batch's answer comes.
type MediaBatchContext struct {
	PromptVersion   string        `json:"prompt_version"`
	SchemaVersion   string        `json:"schema_version"`
	TaxonomyVersion string        `json:"taxonomy_version"`
	Codes           []core.QRCode `json:"codes,omitempty"`
	// Of a video: what was said in it, and the picture of its post's cover
	// in the same request (TakeCover).
	Speech *MediaSpeech `json:"speech,omitempty"`
	Cover  string       `json:"cover,omitempty"`
}

// MediaSpeech is what was said in a video, known before its request is made.
type MediaSpeech struct {
	Transcript string                 `json:"transcript,omitempty"`
	Lang       string                 `json:"lang,omitempty"`
	Source     string                 `json:"source,omitempty"`
	Cut        int                    `json:"cut,omitempty"`
	Pieces     *core.TranscriptPieces `json:"pieces,omitempty"`
	// USD is what hearing it cost.
	USD float64 `json:"usd,omitempty"`
}

// Into puts it into the video's result.
func (v *MediaSpeech) Into(r *core.MediaResult) {
	if v == nil {
		return
	}
	r.Transcript, r.TranscriptLang, r.TranscriptSource = v.Transcript, v.Lang, v.Source
	r.TranscriptCut, r.TranscriptPieces = v.Cut, v.Pieces
}

// withCovers is true for the files $1 that $2's requests carry, and for the
// covers that go with videos among them.
const withCovers = `batch_request = ANY($2) AND (media_id = ANY($1)
	OR media_id IN (SELECT v.batch_context->>'cover' FROM analysis.media_jobs v WHERE v.media_id = ANY($1)))`

// StartMediaBatchRequest records the request that carries a claimed picture
// in the batch being filled, and leases the picture for lease (until the
// batch is sent). It reports false, and records nothing, when the job is no
// longer pending (its file was deleted, or its account erased, meanwhile).
// A video's cover in the same request (c.Cover) is leased with it.
func (s *Store) StartMediaBatchRequest(ctx context.Context, r RequestRow, mediaID string, c MediaBatchContext, lease time.Duration) (bool, error) {
	kept, err := json.Marshal(c)
	if err != nil {
		return false, err
	}
	ok := false
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE analysis.media_jobs SET batch_request = $2, batch_context = $3,
			lease_until = now() + make_interval(secs => $4) WHERE media_id = $1 AND state = 'pending'`, mediaID, r.ID, kept, lease.Seconds())
		if err != nil {
			return err
		}
		if ok = tag.RowsAffected() > 0; !ok {
			return nil
		}
		if c.Cover != "" {
			if _, err := tx.Exec(ctx, `UPDATE analysis.media_jobs SET batch_request = $2, lease_until = now() + make_interval(secs => $3)
				WHERE media_id = $1 AND state = 'pending'`, c.Cover, r.ID, lease.Seconds()); err != nil {
				return err
			}
		}
		return insertRequest(ctx, tx, r)
	})
	return ok && err == nil, err
}

// MediaBatchSent records a batch of pictures the provider has accepted, and
// leases its pictures for lease (the batch's lifetime). From now on a
// deletion of their files loses nothing (MediaGone).
func (s *Store) MediaBatchSent(ctx context.Context, batchID, providerName, model, route string, requests []uuid.UUID, media []string, lease time.Duration) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO analysis.provider_batches (batch_id, provider, model, route, status, requests)
			VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT (batch_id) DO NOTHING`,
			batchID, providerName, model, route, mediaBatchOpen, len(requests)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE analysis.provider_requests SET batch_id = $1 WHERE request_id = ANY($2)`, batchID, requests); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE analysis.media_jobs SET lease_until = now() + make_interval(secs => $3)
			WHERE `+withCovers+` AND state = 'pending'`, media, requests, lease.Seconds())
		return err
	})
}

// ReleaseMediaBatch gives back the pictures of a batch that was never sent:
// its requests failed, so their estimates no longer count, and the pictures
// are due again after delay without having lost a try.
func (s *Store) ReleaseMediaBatch(ctx context.Context, requests []uuid.UUID, media []string, reason string, delay time.Duration) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := failRequests(ctx, tx, requests, reason); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE analysis.media_jobs SET batch_request = NULL, batch_context = NULL, lease_until = NULL,
			tries = greatest(tries - 1, 0), not_before = now() + make_interval(secs => $3)
			WHERE `+withCovers, media, requests, delay.Seconds())
		return err
	})
}

// failRequests closes requests that got no answer: they cost nothing.
func failRequests(ctx context.Context, tx pgx.Tx, ids []uuid.UUID, reason string) error {
	_, err := tx.Exec(ctx, `UPDATE analysis.provider_requests SET status = 'failed', error = left($2, 500), completed_at = now()
		WHERE request_id = ANY($1) AND status = 'submitted'`, ids, reason)
	return err
}

// MediaAlone sends a picture whose batch gave no usable answer back to the
// queue, to go alone in real time, without having lost a try. Nothing
// happens to one that request no longer carries. A cover that went with a
// video waits for it again. unanswered: the request got no answer, and is
// closed as failed.
func (s *Store) MediaAlone(ctx context.Context, request uuid.UUID, mediaID, reason string, unanswered bool) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE analysis.media_jobs SET batch_request = NULL, lease_until = NULL,
			tries = greatest(tries - 1, 0), not_before = now() WHERE media_id <> ALL($1) AND `+withCovers,
			[]string{mediaID}, []uuid.UUID{request}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE analysis.media_jobs SET batch_off = true, batch_request = NULL, batch_context = NULL, lease_until = NULL,
			tries = greatest(tries - 1, 0), not_before = now(), last_error = left('batch: ' || $3, 500)
			WHERE media_id = $1 AND batch_request = $2`, mediaID, request, reason); err != nil {
			return err
		}
		if !unanswered {
			return nil
		}
		return failRequests(ctx, tx, []uuid.UUID{request}, reason)
	})
}

// MediaOfBatch is a picture's job as it is when its batch's answer comes.
type MediaOfBatch struct {
	Job     core.MediaJob
	Context MediaBatchContext
	// Open: its result is still wanted, also when its file was deleted
	// meanwhile (state gone) or given up on. Not one that has a result
	// already, nor one that was erased.
	Open bool
}

// MediaOfBatch loads the job of a picture whose batch has answered; ok is
// false when there is none any more (erased).
func (s *Store) MediaOfBatch(ctx context.Context, mediaID string) (m MediaOfBatch, ok bool, err error) {
	var kept []byte
	m.Job, err = scanMediaJob(s.DB.QueryRow(ctx, `SELECT `+mediaJobColumns+`, m.batch_context, m.state NOT IN ('done', 'skipped')
		FROM analysis.media_jobs m WHERE m.media_id = $1`, mediaID), &kept, &m.Open)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, false, nil
	}
	if err != nil {
		return m, false, fmt.Errorf("picture of a batch: %w", err)
	}
	if len(kept) > 0 {
		if err := json.Unmarshal(kept, &m.Context); err != nil {
			return m, false, fmt.Errorf("picture of a batch: %w", err)
		}
	}
	return m, true, nil
}

// MediaTwinInBatch reports whether another file with the same bytes (SHA-256),
// or the file same ("": none), is in a batch now: its result will do for both.
func (s *Store) MediaTwinInBatch(ctx context.Context, sha256, mediaID, same string) (bool, error) {
	if sha256 == "" && same == "" {
		return false, nil
	}
	var ok bool
	err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.media_jobs
			WHERE $1 <> '' AND sha256 = $1 AND media_id <> $2 AND state = 'pending' AND `+mediaInBatch+`)
		OR EXISTS (SELECT 1 FROM analysis.media_jobs WHERE media_id = $3 AND state = 'pending' AND `+mediaInBatch+`)`, sha256, mediaID, same).Scan(&ok)
	return ok, err
}

// ClaimMediaBatches is ClaimOpenBatches for the batches of pictures.
func (s *Store) ClaimMediaBatches(ctx context.Context, limit int, lease time.Duration) ([]OpenBatch, error) {
	return s.claimBatches(ctx, mediaBatchOpen, limit, lease)
}

// MediaBatches counts the batches of pictures in progress, and the pictures
// in one, sent or being filled.
func (s *Store) MediaBatches(ctx context.Context) (batches, pictures int64, err error) {
	err = s.DB.QueryRow(ctx, `SELECT (SELECT count(*) FROM analysis.provider_batches WHERE status = $1),
		(SELECT count(*) FROM analysis.media_jobs WHERE state = 'pending' AND `+mediaInBatch+`)`, mediaBatchOpen).Scan(&batches, &pictures)
	return batches, pictures, err
}
