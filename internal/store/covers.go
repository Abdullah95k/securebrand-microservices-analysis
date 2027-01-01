package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// A video post's cover says little that the video doesn't, and costs as much
// as any picture: read together with the video (analysis.media.video.
// with_cover) it costs a fraction. Both are files of their own, announced
// apart.

// PostVideo says what else of a post was announced beside its cover.
type PostVideo struct {
	// Waits: its video is still to be read. Known: it has one.
	Waits, Known bool
	// Photos: it has photos of its own.
	Photos bool
}

// PostVideo looks up the video of a cover's post.
func (s *Store) PostVideo(ctx context.Context, postID string) (v PostVideo, err error) {
	err = s.DB.QueryRow(ctx, `SELECT coalesce(bool_or(kind IN ('video', 'reel') AND state = 'pending'), false),
		coalesce(bool_or(kind IN ('video', 'reel')), false), coalesce(bool_or(kind = 'image' AND role = 'content'), false)
		FROM analysis.media_jobs WHERE owner_content_id = $1`, postID).Scan(&v.Waits, &v.Known, &v.Photos)
	return v, err
}

// TakeCover leases the cover of a post that waits to be read, if there is
// one, for the request about the post's video. It is due again (ReleaseMedia)
// when that request comes to nothing.
func (s *Store) TakeCover(ctx context.Context, postID string, lease time.Duration) (core.MediaJob, bool, error) {
	j, err := scanMediaJob(s.DB.QueryRow(ctx, `UPDATE analysis.media_jobs m
		SET lease_until = now() + make_interval(secs => $2), tries = m.tries + 1
		WHERE m.media_id = (SELECT media_id FROM analysis.media_jobs WHERE owner_content_id = $1 AND kind = 'image' AND role = 'cover'
			AND state = 'pending' AND (lease_until IS NULL OR lease_until < now())
			ORDER BY received_at LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING `+mediaJobColumns, postID, lease.Seconds()))
	if errors.Is(err, pgx.ErrNoRows) {
		return j, false, nil
	}
	if err != nil {
		return j, false, fmt.Errorf("cover of a post: %w", err)
	}
	return j, true, nil
}

// ReadWithVideo is why a cover has no result of its own: what it shows is in
// its video's.
const ReadWithVideo = "read_with_video"

// finishCover closes a cover that was read with its video.
func (s *Store) finishCover(ctx context.Context, tx pgx.Tx, j *core.MediaJob, consumer string) error {
	if own, err := s.suppressClaimed(ctx, tx, j); err != nil || own {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE analysis.media_jobs SET state = 'skipped', last_error = $2, done_at = now(), lease_until = NULL,
		batch_request = NULL, batch_context = NULL WHERE media_id = $1 AND state NOT IN ('done', 'skipped')`, j.MediaID, ReadWithVideo)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	return ackTx(ctx, tx, j, consumer, "skipped", ReadWithVideo, "")
}

// CoverPair is a post's cover and its video, both still to be read.
type CoverPair struct{ Cover, Video core.MediaJob }

// SampleCovers draws up to n posts whose cover and video both wait to be read:
// only then are both files still there. The same seed draws the same ones as
// long as they wait. Read-only: nothing is leased.
func (s *Store) SampleCovers(ctx context.Context, n int, seed uint64) ([]CoverPair, error) {
	rows, err := s.DB.Query(ctx, `SELECT c.media_id, v.media_id FROM analysis.media_jobs c
		JOIN LATERAL (SELECT media_id FROM analysis.media_jobs WHERE owner_content_id = c.owner_content_id AND kind IN ('video', 'reel')
			AND state = 'pending' ORDER BY received_at LIMIT 1) v ON true
		WHERE c.state = 'pending' AND c.kind = 'image' AND c.role = 'cover' AND split_part(c.owner_content_id, ':', 2) = 'post'
		ORDER BY md5(c.media_id || $2), c.media_id LIMIT $1`, n, strconv.FormatUint(seed, 10))
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (p [2]string, err error) {
		return p, r.Scan(&p[0], &p[1])
	})
	if err != nil {
		return nil, err
	}
	out := make([]CoverPair, 0, len(ids))
	for _, id := range ids {
		var p CoverPair
		for i, j := range []*core.MediaJob{&p.Cover, &p.Video} {
			if *j, err = scanMediaJob(s.DB.QueryRow(ctx, `SELECT `+mediaJobColumns+` FROM analysis.media_jobs m WHERE m.media_id = $1`, id[i])); err != nil {
				return nil, err
			}
		}
		out = append(out, p)
	}
	return out, nil
}
