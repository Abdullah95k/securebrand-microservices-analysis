package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// Outcomes of a second speech model's hearing of a video.
const (
	SpeechOK      = "ok"
	SpeechFailed  = "failed"
	SpeechTimeout = "timeout"
)

// SpeechLong is the length over which a video counts as a long one in the
// comparison of two speech models.
const SpeechLong = 60 * time.Second

// SpeechComparison is one video heard by two speech models: Reference is
// the text of today's, which counts, Text the second's (Outcome ok).
type SpeechComparison struct {
	MediaID string
	Model   string
	Outcome string
	// Place is the pair's number on the reader's page; SecondFirst: the
	// page calls the second model's text A.
	Place          int
	SecondFirst    bool
	Seconds        float64
	LoudBackground bool
	ReferenceModel string
	Reference      string
	ReferenceMS    int64
	Text           string
	LatencyMS      int64
	Pieces         *core.TranscriptPieces
	// Owner and Account are the video's post and account as they are now
	// (read only).
	Owner, Account string
}

// SpeechRun is one model's comparison, from its first video on.
type SpeechRun struct {
	Model             string
	StartedAt, StopAt time.Time
	Videos            int
	// LastPlace is the last number given to a pair.
	LastPlace int
}

// SpeechState is what decides whether the comparison takes a video.
type SpeechState struct {
	StartedAt time.Time
	// Done videos have both texts; of them, those over SpeechLong and those
	// with a loud background. Failed ones have no second text.
	Done, Failed, Long, Loud int
	// OfAccount are the account's videos among them, failed or not.
	OfAccount int
}

// WaitingVideos counts the new posts' videos due for the speech model within
// soon and not taken yet. Old posts' videos (history) wait by design, and
// don't mean that the model has fallen behind.
func (s *Store) WaitingVideos(ctx context.Context, soon time.Duration) (n int, err error) {
	err = s.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.media_jobs WHERE state = 'pending' AND kind IN ('video', 'reel', 'comment_video')
		AND NOT history AND not_before <= now() + make_interval(secs => $1) AND (lease_until IS NULL OR lease_until < now())`, soon.Seconds()).Scan(&n)
	return n, err
}

// ClaimSpeechCompare takes the second model for one video, for at most hold:
// one at a time, over all workers, so that its speed is measured and it
// never has a queue. The first claim starts the comparison.
func (s *Store) ClaimSpeechCompare(ctx context.Context, model string, videos int, stopAfter, hold time.Duration) (ok bool, err error) {
	err = s.DB.QueryRow(ctx, `INSERT INTO analysis.speech_comparison_runs AS r (model, stop_at, videos, busy_until)
			VALUES ($1, now() + make_interval(secs => $2), $3, now() + make_interval(secs => $4))
		ON CONFLICT (model) DO UPDATE SET stop_at = r.started_at + make_interval(secs => $2), videos = $3, busy_until = EXCLUDED.busy_until
			WHERE r.busy_until <= now()
		RETURNING true`, model, stopAfter.Seconds(), videos, hold.Seconds()).Scan(&ok)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return ok, err
}

// ReleaseSpeechCompare gives the model back. A comparison that has kept
// nothing yet hasn't started: its time runs from the first video kept.
func (s *Store) ReleaseSpeechCompare(ctx context.Context, model string) error {
	b := &pgx.Batch{}
	b.Queue(`UPDATE analysis.speech_comparison_runs SET busy_until = now() WHERE model = $1`, model)
	b.Queue(`DELETE FROM analysis.speech_comparison_runs WHERE model = $1 AND last_place = 0
		AND NOT EXISTS (SELECT 1 FROM analysis.speech_comparisons WHERE model = $1)`, model)
	return s.DB.SendBatch(ctx, b).Close()
}

// SpeechCompareState reads how far the comparison is, for a video of the
// account.
func (s *Store) SpeechCompareState(ctx context.Context, model, account string) (st SpeechState, err error) {
	err = s.DB.QueryRow(ctx, `SELECT r.started_at,
			count(*) FILTER (WHERE c.outcome = 'ok'), count(*) FILTER (WHERE c.outcome <> 'ok'),
			count(*) FILTER (WHERE c.outcome = 'ok' AND c.seconds > $3), count(*) FILTER (WHERE c.outcome = 'ok' AND c.loud_background),
			count(*) FILTER (WHERE a.source_id = $2)
		FROM analysis.speech_comparison_runs r
		LEFT JOIN (analysis.speech_comparisons c JOIN analysis.media_analyses a USING (media_id)) ON c.model = r.model
		WHERE r.model = $1 GROUP BY r.started_at`, model, account, SpeechLong.Seconds()).
		Scan(&st.StartedAt, &st.Done, &st.Failed, &st.Long, &st.Loud, &st.OfAccount)
	return st, err
}

// SaveSpeechComparison keeps one, under the next number when both texts are
// there. It reports false when the video's analysis is gone (erased
// meanwhile).
func (s *Store) SaveSpeechComparison(ctx context.Context, c SpeechComparison) (saved bool, err error) {
	var pieces []byte
	if c.Pieces != nil {
		if pieces, err = json.Marshal(c.Pieces); err != nil {
			return false, err
		}
	}
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var there bool
		err := tx.QueryRow(ctx, `SELECT true FROM analysis.media_analyses WHERE media_id = $1 FOR KEY SHARE`, c.MediaID).Scan(&there)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		var place *int
		var text *string
		if c.Outcome == SpeechOK {
			text = &c.Text
			if err := tx.QueryRow(ctx, `UPDATE analysis.speech_comparison_runs SET last_place = last_place + 1 WHERE model = $1
				RETURNING last_place`, c.Model).Scan(&place); err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, `INSERT INTO analysis.speech_comparisons (media_id, model, outcome, place, second_first, seconds,
				loud_background, reference_model, reference, reference_ms, transcript, latency_ms, pieces)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13) ON CONFLICT (media_id, model) DO NOTHING`,
			c.MediaID, c.Model, c.Outcome, place, c.SecondFirst, c.Seconds, c.LoudBackground, c.ReferenceModel, c.Reference, c.ReferenceMS,
			text, c.LatencyMS, pieces)
		saved = tag.RowsAffected() == 1
		return err
	})
	return saved && err == nil, err
}

// SpeechRuns lists the comparisons, the latest first.
func (s *Store) SpeechRuns(ctx context.Context) ([]SpeechRun, error) {
	rows, err := s.DB.Query(ctx, `SELECT model, started_at, stop_at, videos, last_place FROM analysis.speech_comparison_runs ORDER BY started_at DESC, model`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (x SpeechRun, err error) {
		err = r.Scan(&x.Model, &x.StartedAt, &x.StopAt, &x.Videos, &x.LastPlace)
		return x, err
	})
}

// SpeechComparisons lists a model's comparisons by their number, the failed
// ones last.
func (s *Store) SpeechComparisons(ctx context.Context, model string) ([]SpeechComparison, error) {
	rows, err := s.DB.Query(ctx, `SELECT c.media_id, c.model, c.outcome, coalesce(c.place, 0), c.second_first, c.seconds, c.loud_background,
			c.reference_model, c.reference, c.reference_ms, coalesce(c.transcript, ''), c.latency_ms, c.pieces,
			coalesce(a.owner_content_id, ''), coalesce(a.source_id, '')
		FROM analysis.speech_comparisons c JOIN analysis.media_analyses a USING (media_id)
		WHERE c.model = $1 ORDER BY c.place NULLS LAST, c.compared_at`, model)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (c SpeechComparison, err error) {
		var pieces []byte
		if err = r.Scan(&c.MediaID, &c.Model, &c.Outcome, &c.Place, &c.SecondFirst, &c.Seconds, &c.LoudBackground, &c.ReferenceModel,
			&c.Reference, &c.ReferenceMS, &c.Text, &c.LatencyMS, &pieces, &c.Owner, &c.Account); err != nil || pieces == nil {
			return c, err
		}
		c.Pieces = new(core.TranscriptPieces)
		return c, json.Unmarshal(pieces, c.Pieces)
	})
}
