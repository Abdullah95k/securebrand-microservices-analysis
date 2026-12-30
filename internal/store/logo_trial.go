package store

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/logos"
)

// The parts of a logo test's sample: pictures at random, and several of the
// same page, so that a page's own logo comes back.
const (
	LogoAny  = "any"
	LogoPage = "page"
)

// LogoSample says which pictures a new run of the logo finder's test draws.
type LogoSample struct {
	Since time.Time
	// Any pictures of each platform at random; Pages pages of each platform,
	// with PerPage pictures each.
	Any, Pages, PerPage int
	Seed                uint64
}

// logoSpares: twice the pictures wanted are drawn, since some files are
// deleted by now or can't be read.
const logoSpares = 2

// logoFileSQL: the pictures and videos of posts (m), never of a comment, nor
// an account's own pictures, nor a video's cover.
const logoFileSQL = `m.state IN ('done', 'pending') AND m.source_id <> '' AND m.owner_content_id NOT LIKE '%:comment:%'
	AND m.kind IN ('photo', 'image', 'video', 'reel') AND coalesce(m.role, '') NOT IN ('profile_picture', 'banner', 'thumbnail')`

// DrawLogoPictures draws a run's pictures, once: a run that has some keeps
// them. It returns how many the run has. Files that still wait for the paid
// reading come first: a collector deletes its file soon after we have read it.
func (s *Store) DrawLogoPictures(ctx context.Context, run string, c LogoSample) (n int, err error) {
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM analysis.logo_trial_pictures WHERE run = $1`, run).Scan(&n); err != nil || n > 0 {
			return err
		}
		tag, err := tx.Exec(ctx, `WITH files AS MATERIALIZED (
				SELECT m.media_id, m.platform, m.source_id, m.state = 'pending' AS waits, md5(m.media_id || $3) AS turn
				FROM analysis.media_jobs m
				WHERE m.received_at >= $2 AND (m.delete_after IS NULL OR m.delete_after > now() + interval '3 hours') AND `+logoFileSQL+`
			), at_random AS (
				SELECT media_id, platform, nth FROM (
					SELECT media_id, platform, row_number() OVER (PARTITION BY platform ORDER BY waits DESC, turn, media_id) AS nth FROM files) d
				WHERE nth <= $4
			), pages AS (
				SELECT platform, source_id, row_number() OVER (PARTITION BY platform
					ORDER BY count(*) FILTER (WHERE waits) >= $7 DESC, md5(source_id || $3), source_id) AS nth
				FROM files WHERE media_id NOT IN (SELECT media_id FROM at_random)
				GROUP BY platform, source_id HAVING count(*) >= $7
			), of_pages AS (
				SELECT f.media_id, p.platform, p.nth AS page, row_number() OVER (PARTITION BY f.source_id ORDER BY f.waits DESC, f.turn, f.media_id) AS nth
				FROM pages p JOIN files f USING (platform, source_id)
				WHERE p.nth <= $5 AND f.media_id NOT IN (SELECT media_id FROM at_random)
			), drawn AS (
				SELECT media_id, 'any' AS part, nth, platform, 0 AS page FROM at_random
				UNION ALL
				SELECT media_id, 'page', nth, platform, page FROM of_pages WHERE nth <= $6
			)
			INSERT INTO analysis.logo_trial_pictures (run, media_id, part, number)
			SELECT $1, media_id, part, row_number() OVER (ORDER BY part, page, nth, platform) FROM drawn`,
			run, c.Since, strconv.FormatUint(c.Seed, 10), c.Any*logoSpares, c.Pages, c.PerPage*logoSpares, c.PerPage)
		n = int(tag.RowsAffected())
		return err
	})
	return n, err
}

// LogoPicture is one picture of a logo test.
type LogoPicture struct {
	Number int
	Part   string
	State  string
	Job    core.MediaJob
	// Frame and FrameMS: a video's frame, and its time.
	Frame   int
	FrameMS int64
	Width   int
	Height  int
	// Finder and Embedder: the models. FindMS and EmbedMS: their time.
	Finder, Embedder string
	FindMS, EmbedMS  float32
	// Copy: a smaller JPEG, only of the pictures for the page.
	Copy []byte
}

// LogoPictures lists a run's pictures in the order of their numbers.
func (s *Store) LogoPictures(ctx context.Context, run string) ([]LogoPicture, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+mediaJobColumns+`, p.number, p.part, p.state, p.frame, p.frame_ms, p.width, p.height,
			p.finder, p.embedder, p.find_ms, p.embed_ms, p.picture
		FROM analysis.logo_trial_pictures p JOIN analysis.media_jobs m USING (media_id) WHERE p.run = $1 ORDER BY p.number`, run)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (p LogoPicture, err error) {
		p.Job, err = scanMediaJob(r, &p.Number, &p.Part, &p.State, &p.Frame, &p.FrameMS, &p.Width, &p.Height,
			&p.Finder, &p.Embedder, &p.FindMS, &p.EmbedMS, &p.Copy)
		return p, err
	})
}

// SaveLogoPicture keeps what was found in a picture; a nil result: its file
// is gone or can't be read.
func (s *Store) SaveLogoPicture(ctx context.Context, run string, p LogoPicture, r *logos.Result) error {
	if r == nil {
		_, err := s.DB.Exec(ctx, `UPDATE analysis.logo_trial_pictures SET state = 'gone' WHERE run = $1 AND media_id = $2`, run, p.Job.MediaID)
		return err
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE analysis.logo_trial_pictures SET state = 'done', frame = $3, frame_ms = $4, width = $5, height = $6,
				finder = $7, embedder = $8, find_ms = $9, embed_ms = $10, picture = $11
			WHERE run = $1 AND media_id = $2 AND state = 'waiting'`, run, p.Job.MediaID, p.Frame, p.FrameMS, r.Width, r.Height,
			r.Finder, r.Embedder, r.Millis.Find, r.Millis.Embed, p.Copy)
		if err != nil || tag.RowsAffected() == 0 { // erased meanwhile
			return err
		}
		for i, x := range r.Places {
			if _, err := tx.Exec(ctx, `INSERT INTO analysis.logo_trial_places (run, media_id, place, x, y, w, h, score, vector, crop)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
				run, p.Job.MediaID, i+1, x.Box[0], x.Box[1], x.Box[2], x.Box[3], x.Score, x.Vector, x.Crop); err != nil {
				return err
			}
		}
		return nil
	})
}

// SpareLogoPictures marks the pictures that aren't needed: enough of their
// kind were done.
func (s *Store) SpareLogoPictures(ctx context.Context, run string, numbers []int) error {
	_, err := s.DB.Exec(ctx, `UPDATE analysis.logo_trial_pictures SET state = 'spare' WHERE run = $1 AND state = 'waiting' AND number = ANY($2)`, run, numbers)
	return err
}

// LogoPlace is a place found in a run's picture.
type LogoPlace struct {
	Picture int // the picture's number
	Nth     int // 1 is the surest
	logos.Place
}

// LogoPlaces lists the places found in a run's pictures.
func (s *Store) LogoPlaces(ctx context.Context, run string) ([]LogoPlace, error) {
	rows, err := s.DB.Query(ctx, `SELECT p.number, x.place, x.x, x.y, x.w, x.h, x.score, x.vector, x.crop
		FROM analysis.logo_trial_places x JOIN analysis.logo_trial_pictures p USING (run, media_id)
		WHERE x.run = $1 ORDER BY p.number, x.place`, run)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (p LogoPlace, err error) {
		err = r.Scan(&p.Picture, &p.Nth, &p.Box[0], &p.Box[1], &p.Box[2], &p.Box[3], &p.Score, &p.Vector, &p.Crop)
		return p, err
	})
}

// ReadLogos counts the logos today's paid reading named in a run's pictures,
// by the picture's number; one that wasn't read isn't in it.
func (s *Store) ReadLogos(ctx context.Context, run string) (map[int]int, error) {
	rows, err := s.DB.Query(ctx, `SELECT p.number, CASE WHEN jsonb_typeof(a.logos) = 'array' THEN jsonb_array_length(a.logos) ELSE 0 END
		FROM analysis.logo_trial_pictures p JOIN analysis.media_analyses a USING (media_id) WHERE p.run = $1`, run)
	if err != nil {
		return nil, err
	}
	out := map[int]int{}
	var number, n int
	_, err = pgx.ForEachRow(rows, []any{&number, &n}, func() error {
		out[number] = n
		return nil
	})
	return out, err
}

// ClearLogoTrial removes a run: its copies of pictures, places and
// fingerprints. Nothing else is touched.
func (s *Store) ClearLogoTrial(ctx context.Context, run string) (int64, error) {
	tag, err := s.DB.Exec(ctx, `DELETE FROM analysis.logo_trial_pictures WHERE run = $1`, run)
	if err != nil {
		return 0, fmt.Errorf("clear the logo test %q: %w", run, err)
	}
	return tag.RowsAffected(), nil
}
