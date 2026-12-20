package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// A face file's status: its faces were looked for (and kept, if any), or
// the face server couldn't read it (trying again won't help).
const (
	FacesChecked    = "checked"
	FacesUnreadable = "unreadable"
)

// FaceDims is the length of the face vectors (SFace's 128 numbers).
const FaceDims = 128

// FaceFile is what the face server found in one file (REQ-028).
type FaceFile struct {
	SHA256             string
	Status             string
	Detector, Embedder string
	// Width and Height as read (its EXIF orientation applied): the boxes'
	// frame (a video's frames, as taken). Frames: the pictures looked at
	// (1 for an image).
	Width, Height, Frames int
	// Found at the detector's min_score; Kept, or counted as too small,
	// turned too far, over max_faces or blurred, or (a video) as a
	// duplicate of a person whose better face is kept.
	Found, Kept, Small, Turned, OverLimit, Blurred, Duplicate int
}

// StoredFace is one kept face, its crop already in the faces bucket.
type StoredFace struct {
	// FrameMS: a video frame's time; nil for an image.
	FrameMS *int64
	// Index: its place in its picture, the largest first.
	Index     int
	Box       [4]float32
	Landmarks [5][2]float32
	Score     float32
	Yaw, Roll float32
	Sharpness float32
	Quality   float32
	Embedder  string
	Vector    []float32
	CropKey   string
}

// EnsureFaces makes analysis.faces: the kept faces with their vectors
// (pgvector's halfvec, 128 values). It is idempotent, and kept out of the
// migrations so a database without pgvector still migrates (ErrNoVector
// until a superuser adds it). The nearest-neighbour index comes with the
// matching (F3).
func (s *Store) EnsureFaces(ctx context.Context) error {
	if err := s.ensureVector(ctx); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('analysis.faces'))`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, fmt.Sprintf(`CREATE TABLE IF NOT EXISTS analysis.faces (
			face_id    bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			sha256     text NOT NULL REFERENCES analysis.face_files ON DELETE CASCADE,
			frame_ms   bigint,             -- a video frame's time; NULL for an image
			idx        smallint NOT NULL,  -- its place in its picture, the largest first
			box        real[] NOT NULL,    -- left, top, width, height in the file's pixels
			landmarks  real[] NOT NULL,    -- eyes, nose tip, mouth corners: x, y each
			score      real NOT NULL,      -- the detector's confidence
			yaw        real NOT NULL,
			roll       real NOT NULL,
			sharpness  real NOT NULL,
			quality    real NOT NULL,
			embedder   text NOT NULL,      -- vectors are only compared within one embedder
			vector     halfvec(%d) NOT NULL,
			crop_key   text NOT NULL,      -- in analysis.faces.bucket
			created_at timestamptz NOT NULL DEFAULT now(),
			UNIQUE NULLS NOT DISTINCT (sha256, frame_ms, idx)
		)`, FaceDims))
		return err
	})
}

// FacesChecked reports whether a file's faces were looked for already
// (whatever was found, or if the server couldn't read it).
func (s *Store) FacesChecked(ctx context.Context, sha256 string) (bool, error) {
	var ok bool
	err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.face_files WHERE sha256 = $1)`, sha256).Scan(&ok)
	return ok, err
}

// LinkFaceMedia links a media item to a file whose faces were looked for.
func (s *Store) LinkFaceMedia(ctx context.Context, sha256 string, j core.MediaJob) error {
	_, err := s.DB.Exec(ctx, linkFaceMediaSQL, sha256, j.MediaID, j.Platform, j.SourceID, j.OwnerContentID, j.Kind)
	return err
}

const linkFaceMediaSQL = `INSERT INTO analysis.face_media (sha256, media_id, platform, source_id, owner_content_id, kind)
	VALUES ($1, $2, $3, nullif($4, ''), nullif($5, ''), $6) ON CONFLICT (sha256, media_id) DO NOTHING`

// StoreFaces keeps a file's faces and links the media item to it, in one
// transaction. A file stored meanwhile by another worker (the same file
// under another media ID) keeps its faces: this one is only linked, and
// stored is false.
func (s *Store) StoreFaces(ctx context.Context, f FaceFile, faces []StoredFace, j core.MediaJob) (stored bool, err error) {
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO analysis.face_files (sha256, status, detector, embedder, width, height, frames,
			found, kept, small, turned, over_limit, blurred, duplicate)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14) ON CONFLICT (sha256) DO NOTHING`,
			f.SHA256, f.Status, f.Detector, f.Embedder, f.Width, f.Height, f.Frames,
			f.Found, f.Kept, f.Small, f.Turned, f.OverLimit, f.Blurred, f.Duplicate)
		if err != nil {
			return err
		}
		stored = tag.RowsAffected() == 1
		if stored && len(faces) > 0 {
			b := &pgx.Batch{}
			for _, x := range faces {
				if len(x.Vector) != FaceDims {
					return fmt.Errorf("store: a face vector of %d values, want %d", len(x.Vector), FaceDims)
				}
				marks := make([]float32, 0, 10)
				for _, p := range x.Landmarks {
					marks = append(marks, p[0], p[1])
				}
				b.Queue(`INSERT INTO analysis.faces (sha256, frame_ms, idx, box, landmarks, score, yaw, roll, sharpness, quality,
					embedder, vector, crop_key) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12::halfvec, $13)`,
					f.SHA256, x.FrameMS, x.Index, x.Box[:], marks, x.Score, x.Yaw, x.Roll, x.Sharpness, x.Quality,
					x.Embedder, VectorLiteral(x.Vector), x.CropKey)
			}
			if err := tx.SendBatch(ctx, b).Close(); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, linkFaceMediaSQL, f.SHA256, j.MediaID, j.Platform, j.SourceID, j.OwnerContentID, j.Kind)
		return err
	})
	return stored, err
}

// FaceCropDeletes returns up to limit crop keys waiting to be deleted from
// the faces bucket, those tried least first.
func (s *Store) FaceCropDeletes(ctx context.Context, limit int) ([]string, error) {
	rows, err := s.DB.Query(ctx, `SELECT crop_key FROM analysis.face_crop_deletes ORDER BY tries, queued_at LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// FaceCropsDeleted forgets crop keys deleted from the bucket.
func (s *Store) FaceCropsDeleted(ctx context.Context, keys []string) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM analysis.face_crop_deletes WHERE crop_key = ANY($1)`, keys)
	return err
}

// FaceCropDeleteFailed counts a failed delete: the key is tried again later.
func (s *Store) FaceCropDeleteFailed(ctx context.Context, key string) error {
	_, err := s.DB.Exec(ctx, `UPDATE analysis.face_crop_deletes SET tries = tries + 1 WHERE crop_key = $1`, key)
	return err
}

// eraseFaces unlinks the media an erasure covers (where, on
// analysis.face_media: source_id or owner_content_id) from their files. A
// file no other media carries any more goes with its faces; its crops wait
// in analysis.face_crop_deletes for the media role to delete them.
func eraseFaces(ctx context.Context, tx pgx.Tx, where string, arg any) (map[string]int64, error) {
	stats := map[string]int64{}
	rows, err := tx.Query(ctx, `DELETE FROM analysis.face_media WHERE `+where+` RETURNING sha256`, arg)
	if err != nil {
		return nil, fmt.Errorf("erase face links: %w", err)
	}
	shas, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("erase face links: %w", err)
	}
	stats["face_links"] = int64(len(shas))
	if len(shas) == 0 {
		return stats, nil
	}
	// Files still carried by a media item that isn't erased stay.
	rows, err = tx.Query(ctx, `SELECT DISTINCT f.sha256 FROM unnest($1::text[]) AS f(sha256)
		WHERE NOT EXISTS (SELECT 1 FROM analysis.face_media m WHERE m.sha256 = f.sha256)`, shas)
	if err != nil {
		return nil, err
	}
	gone, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(gone) == 0 {
		return stats, err
	}
	var hasFaces bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('analysis.faces') IS NOT NULL`).Scan(&hasFaces); err != nil {
		return nil, err
	}
	if hasFaces {
		tag, err := tx.Exec(ctx, `INSERT INTO analysis.face_crop_deletes (crop_key)
			SELECT crop_key FROM analysis.faces WHERE sha256 = ANY($1) ON CONFLICT (crop_key) DO NOTHING`, gone)
		if err != nil {
			return nil, fmt.Errorf("erase face crops: %w", err)
		}
		stats["faces"] = tag.RowsAffected()
	}
	// Their faces go with them (ON DELETE CASCADE).
	tag, err := tx.Exec(ctx, `DELETE FROM analysis.face_files WHERE sha256 = ANY($1)`, gone)
	if err != nil {
		return nil, fmt.Errorf("erase face files: %w", err)
	}
	stats["face_files"] = tag.RowsAffected()
	return stats, nil
}

// FaceAvatarSlot counts one commenter's profile picture sent for its faces
// on now's day (the store's day), and reports whether it was within limit;
// over it, nothing is counted.
func (s *Store) FaceAvatarSlot(ctx context.Context, now time.Time, limit int) (bool, error) {
	var n int
	err := s.DB.QueryRow(ctx, `INSERT INTO analysis.face_avatar_days AS d (day, checked) VALUES ($1::date, 1)
		ON CONFLICT (day) DO UPDATE SET checked = d.checked + 1 WHERE d.checked < $2
		RETURNING checked`, s.DayStart(now).Format(time.DateOnly), limit).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// FaceAvatarUnslot gives back a slot FaceAvatarSlot took, for a picture
// whose faces couldn't be looked for after all (it comes back later).
func (s *Store) FaceAvatarUnslot(ctx context.Context, now time.Time) error {
	_, err := s.DB.Exec(ctx, `UPDATE analysis.face_avatar_days SET checked = checked - 1 WHERE day = $1::date AND checked > 0`,
		s.DayStart(now).Format(time.DateOnly))
	return err
}
