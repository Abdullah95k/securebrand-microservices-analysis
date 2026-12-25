package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// soundCoverSQL matches the rows of a sound's cover, in the tables that hold
// a file's kind and owner (core.MediaJob.SoundCover).
const soundCoverSQL = `kind = 'image' AND owner_content_id LIKE '%:audio:%'`

// erases reports whether this process applies erasures: apply mode, with the
// hash key.
func (s *Store) erases() bool { return s.ErasureMode == config.ErasureApply && len(s.ErasureKey) > 0 }

// WithdrawMedia notes the media files their collector withdrew (records
// without a value on content.media.v1), and in apply mode erases those that
// are a sound's cover, as an erased account's own pictures are. In record
// mode they wait; in off mode nothing is kept. A file held as anything else
// isn't touched or noted: what an erasure does with those follows from the
// account. It returns how many IDs are new, and how many covers it erased.
func (s *Store) WithdrawMedia(ctx context.Context, ids []string, consumer string) (noted, erased int, err error) {
	if s.ErasureMode == config.ErasureOff || len(ids) == 0 {
		return 0, 0, nil
	}
	// Alone under the erasure lock first: a write that checks the list
	// (withdrawn) either finishes before and is erased below, or sees it.
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('analysis.erasure'))`); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO analysis.withdrawn_media (media_id)
			SELECT DISTINCT m FROM unnest($1::text[]) AS m
			WHERE NOT EXISTS (SELECT 1 FROM analysis.media_jobs WHERE media_id = m AND (`+soundCoverSQL+`) IS NOT TRUE)
			ON CONFLICT (media_id) DO NOTHING`, ids)
		noted = int(tag.RowsAffected())
		return err
	})
	if err != nil {
		return 0, 0, fmt.Errorf("withdrawn media: %w", err)
	}
	erased, err = s.ApplyWithdrawnMedia(ctx, consumer)
	return noted, erased, err
}

// ApplyWithdrawnMedia erases the covers among the withdrawn files that wait,
// in apply mode only. It returns how many covers it erased.
func (s *Store) ApplyWithdrawnMedia(ctx context.Context, consumer string) (int, error) {
	if !s.erases() {
		return 0, nil
	}
	var some bool
	if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.withdrawn_media WHERE applied_at IS NULL)`).Scan(&some); err != nil || !some {
		return 0, err
	}
	erased := 0
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := holdPublishers(ctx, tx); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `UPDATE analysis.withdrawn_media SET applied_at = now() WHERE applied_at IS NULL RETURNING media_id`)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `SELECT media_id FROM analysis.media_jobs WHERE media_id = ANY($1) AND `+soundCoverSQL+`
			UNION SELECT media_id FROM analysis.media_analyses WHERE media_id = ANY($1) AND `+soundCoverSQL+`
			UNION SELECT media_id FROM analysis.face_media WHERE media_id = ANY($1) AND `+soundCoverSQL, ids)
		if err != nil {
			return err
		}
		covers, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		erased = len(covers)
		return s.erasePictures(ctx, tx, covers, consumer, map[string]int64{})
	})
	if err != nil {
		return 0, fmt.Errorf("withdrawn media: %w", err)
	}
	return erased, nil
}

// withdrawn reports whether the file is a sound's cover its collector
// withdrew: nothing of it is kept. Called after suppressions, in the same
// tx, which holds the erasure lock.
func (s *Store) withdrawn(ctx context.Context, tx pgx.Tx, j *core.MediaJob) (bool, error) {
	if len(s.ErasureKey) == 0 || !j.SoundCover() {
		return false, nil
	}
	var ok bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.withdrawn_media WHERE media_id = $1 AND (applied_at IS NOT NULL OR $2))`,
		j.MediaID, s.erases()).Scan(&ok)
	return ok, err
}

// erasePictures erases pictures that describe a person: their jobs (pending
// ones are acknowledged, so the collector deletes the files), analyses, logo
// mentions, faces and crops, and their records still waiting to be published
// (with the person's names); analysis.media.v1 isn't compacted, so nothing
// more is sent for them. The days of their mentions are worked out again.
// The counts go into stats.
func (s *Store) erasePictures(ctx context.Context, tx pgx.Tx, pics []string, consumer string, stats map[string]int64) error {
	if len(pics) == 0 {
		return nil
	}
	if err := s.ackPendingMedia(ctx, tx, `media_id = ANY($1)`, pics, consumer); err != nil {
		return err
	}
	fs, err := eraseFaces(ctx, tx, `media_id = ANY($1)`, pics)
	if err != nil {
		return err
	}
	for k, v := range fs {
		stats["picture_"+k] += v
	}
	keys := make([]string, len(pics))
	for i, p := range pics {
		keys[i] = publishedID(p)
	}
	for _, q := range []struct {
		name, sql string
		args      []any
	}{
		{"", `INSERT INTO analysis.rollup_dirty (day) SELECT DISTINCT day FROM analysis.entity_mentions
			WHERE content_id = ANY(SELECT 'media:' || m FROM unnest($1::text[]) AS m)
			ON CONFLICT (day) DO UPDATE SET marked_at = now()`, []any{pics}},
		{"picture_mentions", `DELETE FROM analysis.entity_mentions
			WHERE content_id = ANY(SELECT 'media:' || m FROM unnest($1::text[]) AS m)`, []any{pics}},
		{"picture_analyses", `DELETE FROM analysis.media_analyses WHERE media_id = ANY($1)`, []any{pics}},
		{"pictures", `DELETE FROM analysis.media_jobs WHERE media_id = ANY($1)`, []any{pics}},
		{"", `DELETE FROM analysis.outbox WHERE topic = $2 AND key = ANY($1)`, []any{keys, topics.AnalysisMedia}},
	} {
		tag, err := tx.Exec(ctx, q.sql, q.args...)
		if err != nil {
			return fmt.Errorf("erase pictures: %w", err)
		}
		if q.name != "" {
			stats[q.name] += tag.RowsAffected()
		}
	}
	return nil
}
