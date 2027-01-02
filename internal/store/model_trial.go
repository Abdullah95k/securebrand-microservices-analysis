package store

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// Outcomes of a request to a model on trial.
const (
	TrialOK       = "ok"
	TrialInvalid  = "invalid"
	TrialCutShort = "cut_short"
	TrialRefused  = "refused"
	TrialRejected = "rejected"
	TrialError    = "error"
)

// TrialText is one text of a trial of models: its number and the request it
// goes in.
type TrialText struct {
	ContentID string
	CreatedAt time.Time
	Place     int
	Route     string
	Request   int
	// Why it was drawn, for a run that a person marks (marks.Hard); else "".
	Why string
}

// TrialRequest is one request of a trial, answered or not.
type TrialRequest struct {
	Way           string
	Pass, Request int
	Model         string
	Outcome       string
	Error         string
	Texts         int
	Answered      int
	InvalidTopics int
	// Input is without the tokens the server had kept (Cached); Thinking is
	// part of Output.
	Input, Cached, Output, Thinking int
	LatencyMS                       int64
	CostUSD                         float64
}

// TrialReading is a model's reading of one text.
type TrialReading struct {
	Way       string
	Pass      int
	ContentID string
	Result    core.Result
	// Fields are the answers it has at all: a model made for a few things
	// gives no others.
	Fields map[string]bool
	// Seen is what the same answer says of the post's picture (nil: none was
	// read along).
	Seen *SeenPicture
}

// SeenPicture is a post's picture as a run that reads posts read it.
type SeenPicture struct {
	MediaID string           `json:"media_id"`
	Kind    string           `json:"kind"`
	Result  core.MediaResult `json:"result"`
}

// SeenPost is how model_trial_readings keeps a post's reading as a whole that
// came with its picture's. The picture's alone is kept as its "seen".
type SeenPost struct {
	core.Result
	Seen SeenPicture `json:"seen"`
}

// PostMedia is the picture as PostsMedia has one.
func (p *SeenPicture) PostMedia() PostMedia {
	return PostMedia{MediaID: p.MediaID, Kind: p.Kind, Description: p.Result.Description, Writing: p.Result.TextInImage}
}

// SampleTextsEvenly draws up to n texts of each platform at random, among
// those the AI read on route that were published since a time: the same ones
// for the same seed, as long as no more are read. A post brings at most
// perThread of its comments. Read-only.
func (s *Store) SampleTextsEvenly(ctx context.Context, route string, since time.Time, n, perThread int, seed uint64) ([]core.Item, error) {
	return s.sampleTexts(ctx, "", route, since, n, perThread, seed)
}

// SampleTextsWithMedia draws as SampleTextsEvenly does, among the texts of
// posts with a picture or video that was read.
func (s *Store) SampleTextsWithMedia(ctx context.Context, route string, since time.Time, n, perThread int, seed uint64) ([]core.Item, error) {
	return s.sampleTexts(ctx, `AND EXISTS (SELECT 1 FROM analysis.media_analyses m WHERE m.owner_content_id = coalesce(c.thread_id, a.content_id)
		AND (m.description <> '' OR m.text_in_image <> '' OR m.transcript <> ''))`, route, since, n, perThread, seed)
}

// SampleTextsWithSpeech draws as SampleTextsEvenly does, among the texts of posts
// with a video in which at least so many letters are said, by what was written
// down or by the platform's captions. A post that any run had a text of is left
// out: what was seen in those can't be proved with them.
func (s *Store) SampleTextsWithSpeech(ctx context.Context, route string, since time.Time, n, perThread int, seed uint64, letters int) ([]core.Item, error) {
	return s.sampleTexts(ctx, `AND (EXISTS (SELECT 1 FROM analysis.media_analyses m WHERE m.owner_content_id = coalesce(c.thread_id, a.content_id)
			AND length(m.transcript) >= $6)
		OR EXISTS (SELECT 1 FROM analysis.content_index i JOIN analysis.content_items p ON p.created_at = i.created_at AND p.content_id = i.content_id
			WHERE i.content_id = coalesce(c.thread_id, a.content_id) AND length(p.captions) >= $6))
		AND coalesce(c.thread_id, a.content_id) NOT IN (SELECT coalesce(x.thread_id, x.content_id) FROM analysis.model_trial_texts t
			JOIN analysis.content_items x ON x.created_at = t.created_at AND x.content_id = t.content_id)`, route, since, n, perThread, seed, letters)
}

// sampleTexts draws the texts that also lets in; more is for its $6 and on.
func (s *Store) sampleTexts(ctx context.Context, also, route string, since time.Time, n, perThread int, seed uint64, more ...any) ([]core.Item, error) {
	rows, err := s.DB.Query(ctx, `
		SELECT created_at, content_id FROM (
			SELECT created_at, content_id, thread, nth, row_number() OVER (PARTITION BY platform ORDER BY md5(thread || $4), thread, nth) AS place
			FROM (
				SELECT a.created_at, a.content_id, c.platform, coalesce(c.thread_id, a.content_id) AS thread,
					row_number() OVER (PARTITION BY coalesce(c.thread_id, a.content_id) ORDER BY md5(a.content_id || $4), a.content_id) AS nth
				FROM analysis.analyses a
				JOIN analysis.content_items c ON c.created_at = a.created_at AND c.content_id = a.content_id
				WHERE a.is_current AND NOT a.refused AND a.route = $1 AND a.created_at >= $2 AND c.status = 'visible' AND c.text <> '' `+also+`
			) t WHERE nth <= $5
		) u WHERE place <= $3
		ORDER BY md5(thread || $4), thread, nth`, append([]any{route, since, n, strconv.FormatUint(seed, 10), perThread}, more...)...)
	if err != nil {
		return nil, err
	}
	var ats []time.Time
	var ids []string
	var at time.Time
	var id string
	if _, err := pgx.ForEachRow(rows, []any{&at, &id}, func() error {
		ats, ids = append(ats, at), append(ids, id)
		return nil
	}); err != nil {
		return nil, err
	}
	return s.itemsInOrder(ctx, ats, ids)
}

// itemsInOrder loads the items that are still there, in the order given.
func (s *Store) itemsInOrder(ctx context.Context, ats []time.Time, ids []string) ([]core.Item, error) {
	found, err := s.LoadItems(ctx, ats, ids)
	if err != nil {
		return nil, err
	}
	out := make([]core.Item, 0, len(ids))
	for _, id := range ids {
		if it, ok := found[id]; ok {
			out = append(out, it)
		}
	}
	return out, nil
}

// SaveTrialTexts keeps the texts of a new run.
func (s *Store) SaveTrialTexts(ctx context.Context, run string, texts []TrialText) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error { return saveTrialTexts(ctx, tx, run, texts) })
}

func saveTrialTexts(ctx context.Context, tx pgx.Tx, run string, texts []TrialText) error {
	_, err := tx.CopyFrom(ctx, pgx.Identifier{"analysis", "model_trial_texts"},
		[]string{"run", "content_id", "created_at", "place", "route", "request", "why"},
		pgx.CopyFromSlice(len(texts), func(i int) ([]any, error) {
			t := texts[i]
			return []any{run, t.ContentID, t.CreatedAt, t.Place, t.Route, t.Request, t.Why}, nil
		}))
	return err
}

// TrialTexts lists a run's texts by request and number: none, and the run is
// new. An erased text is gone from it.
func (s *Store) TrialTexts(ctx context.Context, run string) ([]TrialText, error) {
	rows, err := s.DB.Query(ctx, `SELECT content_id, created_at, place, route, request, why FROM analysis.model_trial_texts
		WHERE run = $1 ORDER BY request, place`, run)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[TrialText])
}

// TrialItems loads the texts themselves, by content ID: those still visible.
func (s *Store) TrialItems(ctx context.Context, texts []TrialText) (map[string]core.Item, error) {
	ats, ids := make([]time.Time, len(texts)), make([]string, len(texts))
	for i, t := range texts {
		ats[i], ids[i] = t.CreatedAt, t.ContentID
	}
	items, err := s.LoadItems(ctx, ats, ids)
	if err != nil {
		return nil, err
	}
	for id, it := range items {
		if it.Status != core.StatusVisible || it.Text == "" {
			delete(items, id)
		}
	}
	return items, nil
}

// SaveTrialRequest keeps a request and the readings it gave (of texts, or of
// pictures), in place of an earlier try of the same request.
func (s *Store) SaveTrialRequest(ctx context.Context, run string, r TrialRequest, readings map[string]any, pictures bool) error {
	// Not for a text or picture erased meanwhile.
	insert := `INSERT INTO analysis.model_trial_readings (run, way, pass, content_id, result)
		SELECT run, $2, $3, content_id, $5 FROM analysis.model_trial_texts WHERE run = $1 AND content_id = $4
		ON CONFLICT (run, way, pass, content_id) DO UPDATE SET result = excluded.result`
	if pictures {
		insert = `INSERT INTO analysis.model_trial_picture_readings (run, way, pass, media_id, result)
			SELECT run, $2, $3, media_id, $5 FROM analysis.model_trial_pictures WHERE run = $1 AND media_id = $4
			ON CONFLICT (run, way, pass, media_id) DO UPDATE SET result = excluded.result`
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO analysis.model_trial_requests (run, way, pass, request, model, outcome, error, texts, answered,
				invalid_topics, input_tokens, cached_tokens, output_tokens, thinking_tokens, latency_ms, cost_usd)
			VALUES ($1, $2, $3, $4, $5, $6, left($7, 300), $8, $9, $10, $11, $12, $13, $14, $15, $16)
			ON CONFLICT (run, way, pass, request) DO UPDATE SET model = excluded.model, outcome = excluded.outcome, error = excluded.error,
				texts = excluded.texts, answered = excluded.answered, invalid_topics = excluded.invalid_topics,
				input_tokens = excluded.input_tokens, cached_tokens = excluded.cached_tokens, output_tokens = excluded.output_tokens,
				thinking_tokens = excluded.thinking_tokens, latency_ms = excluded.latency_ms, asked_at = now(),
				cost_usd = analysis.model_trial_requests.cost_usd + excluded.cost_usd`,
			run, r.Way, r.Pass, r.Request, r.Model, r.Outcome, r.Error, r.Texts, r.Answered, r.InvalidTopics, r.Input, r.Cached, r.Output,
			r.Thinking, r.LatencyMS, r.CostUSD); err != nil {
			return err
		}
		for id, res := range readings {
			b, err := json.Marshal(res)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, insert, run, r.Way, r.Pass, id, b); err != nil {
				return err
			}
		}
		return nil
	})
}

// TrialRequests lists a run's requests, each model's together, today's first.
func (s *Store) TrialRequests(ctx context.Context, run string) ([]TrialRequest, error) {
	rows, err := s.DB.Query(ctx, `SELECT way, pass, request, model, outcome, error, texts, answered, invalid_topics, input_tokens, cached_tokens,
			output_tokens, thinking_tokens, latency_ms, cost_usd
		FROM analysis.model_trial_requests WHERE run = $1 ORDER BY way <> 'today', way, pass, request`, run)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[TrialRequest])
}

// TrialReadings lists a run's readings.
func (s *Store) TrialReadings(ctx context.Context, run string) ([]TrialReading, error) {
	rows, err := s.DB.Query(ctx, `SELECT way, pass, content_id, result FROM analysis.model_trial_readings WHERE run = $1`, run)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (t TrialReading, err error) {
		var b []byte
		if err = r.Scan(&t.Way, &t.Pass, &t.ContentID, &b); err != nil {
			return t, err
		}
		var has map[string]json.RawMessage
		if err = json.Unmarshal(b, &has); err != nil {
			return t, err
		}
		t.Fields = make(map[string]bool, len(has))
		for f := range has {
			t.Fields[f] = true
		}
		var with struct {
			Seen *SeenPicture `json:"seen"`
		}
		if err = json.Unmarshal(b, &with); err != nil {
			return t, err
		}
		t.Seen = with.Seen
		return t, json.Unmarshal(b, &t.Result)
	})
}

// TopicsNow are the topics of these texts' live readings, by content ID: of
// those that were read, an empty list for a text without one.
func (s *Store) TopicsNow(ctx context.Context, ids []string) (map[string][]string, error) {
	rows, err := s.DB.Query(ctx, `SELECT a.content_id, coalesce(a.topics, '{}') FROM analysis.content_index i
		JOIN analysis.analyses a ON a.created_at = i.created_at AND a.content_id = i.content_id AND a.is_current
		WHERE i.content_id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	var id string
	var topics []string
	_, err = pgx.ForEachRow(rows, []any{&id, &topics}, func() error {
		out[id] = append([]string{}, topics...)
		return nil
	})
	return out, err
}

// TrialSpend is what all trials of models have cost so far.
func (s *Store) TrialSpend(ctx context.Context) (usd float64, err error) {
	err = s.DB.QueryRow(ctx, `SELECT coalesce(sum(cost_usd), 0) FROM analysis.model_trial_requests`).Scan(&usd)
	return usd, err
}

// TrialPicture is one picture of a trial: its request in the run, and the
// file's job.
type TrialPicture struct {
	Request int
	Job     core.MediaJob
}

// TrialPictureReading is a model's reading of one picture.
type TrialPictureReading struct {
	Way     string
	Pass    int
	MediaID string
	Result  core.MediaResult
}

// trialPictureSQL: the pictures of posts and comments (m), not videos nor an
// account's own pictures.
const trialPictureSQL = `m.state IN ('done', 'pending') AND m.kind NOT IN ('video', 'reel', 'comment_video')
	AND coalesce(m.role, '') NOT IN ('profile_picture', 'banner') AND m.kind NOT IN ('profile_pic', 'banner')`

// SampleTrialPictures draws up to n pictures of each of some platforms (none:
// of all) at random among those announced since a time, read already or still
// waiting: the same ones for the same seed, as long as no more arrive.
// Read-only.
func (s *Store) SampleTrialPictures(ctx context.Context, since time.Time, platforms []string, n int, seed uint64) ([]core.MediaJob, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+mediaJobColumns+` FROM (
			SELECT m.media_id, row_number() OVER (PARTITION BY m.platform ORDER BY md5(m.media_id || $3), m.media_id) AS nth
			FROM analysis.media_jobs m WHERE m.received_at >= $1 AND (coalesce(cardinality($4::text[]), 0) = 0 OR m.platform = ANY($4)) AND `+trialPictureSQL+`
		) d JOIN analysis.media_jobs m USING (media_id) WHERE d.nth <= $2 ORDER BY m.platform, d.nth`, since, n, strconv.FormatUint(seed, 10), platforms)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (core.MediaJob, error) { return scanMediaJob(r) })
}

// onlyPictureSQL: a picture (m) of a post, not the cover of one with a video.
const onlyPictureSQL = trialPictureSQL + ` AND m.owner_content_id LIKE '%:post:%'
	AND coalesce(m.role, '') NOT IN ('cover', 'thumbnail') AND m.kind NOT IN ('cover', 'thumbnail')`

// SampleOnlyPictures draws up to n pictures of each platform at random among
// those announced since a time that still wait to be read, and gives those of
// them that are their post's only file: the same ones for the same seed, as long
// as nothing changes. Read-only.
func (s *Store) SampleOnlyPictures(ctx context.Context, since time.Time, n int, seed uint64) ([]core.MediaJob, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+mediaJobColumns+` FROM (
			SELECT m.media_id, row_number() OVER (PARTITION BY m.platform ORDER BY md5(m.media_id || $3), m.media_id) AS nth
			FROM analysis.media_jobs m WHERE m.received_at >= $1 AND m.state = 'pending' AND `+onlyPictureSQL+`
		) d JOIN analysis.media_jobs m USING (media_id) WHERE d.nth <= $2
			AND NOT EXISTS (SELECT FROM analysis.media_jobs o WHERE o.owner_content_id = m.owner_content_id AND o.media_id <> m.media_id)
		ORDER BY m.platform, d.nth`, since, n, strconv.FormatUint(seed, 10))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (core.MediaJob, error) { return scanMediaJob(r) })
}

// PicturesOfPosts are these posts' pictures, one each: the one announced first.
// Read-only.
func (s *Store) PicturesOfPosts(ctx context.Context, posts []string) ([]core.MediaJob, error) {
	rows, err := s.DB.Query(ctx, `SELECT DISTINCT ON (m.owner_content_id) `+mediaJobColumns+`
		FROM analysis.media_jobs m WHERE m.owner_content_id = ANY($1) AND `+onlyPictureSQL+`
		ORDER BY m.owner_content_id, m.received_at, m.media_id`, posts)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (core.MediaJob, error) { return scanMediaJob(r) })
}

// TrialPicturesWritten are the requests of a run's pictures in which a way's
// first reading found at least so many letters.
func (s *Store) TrialPicturesWritten(ctx context.Context, run, way string, letters int) (map[int]bool, error) {
	rows, err := s.DB.Query(ctx, `SELECT p.request FROM analysis.model_trial_picture_readings r JOIN analysis.model_trial_pictures p USING (run, media_id)
		WHERE r.run = $1 AND r.way = $2 AND r.pass = 1 AND char_length(r.result->>'text_in_image') >= $3`, run, way, letters)
	if err != nil {
		return nil, err
	}
	requests, err := pgx.CollectRows(rows, pgx.RowTo[int])
	out := make(map[int]bool, len(requests))
	for _, r := range requests {
		out[r] = true
	}
	return out, err
}

// SaveTrialPictures keeps the pictures of a new run.
func (s *Store) SaveTrialPictures(ctx context.Context, run string, ps []TrialPicture) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		for _, p := range ps {
			// Not one erased meanwhile.
			if _, err := tx.Exec(ctx, `INSERT INTO analysis.model_trial_pictures (run, media_id, request)
				SELECT $1, media_id, $3 FROM analysis.media_jobs WHERE media_id = $2`, run, p.Job.MediaID, p.Request); err != nil {
				return err
			}
		}
		return nil
	})
}

// TrialPictures lists a run's pictures in the order of their requests.
func (s *Store) TrialPictures(ctx context.Context, run string) ([]TrialPicture, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+mediaJobColumns+`, p.request FROM analysis.model_trial_pictures p
		JOIN analysis.media_jobs m USING (media_id) WHERE p.run = $1 ORDER BY p.request`, run)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (p TrialPicture, err error) {
		p.Job, err = scanMediaJob(r, &p.Request)
		return p, err
	})
}

// SaveTrialCopy keeps a small copy of one of a run's pictures, unless it was
// erased meanwhile.
func (s *Store) SaveTrialCopy(ctx context.Context, run, mediaID string, jpeg []byte) error {
	_, err := s.DB.Exec(ctx, `UPDATE analysis.model_trial_pictures SET copy = $3 WHERE run = $1 AND media_id = $2`, run, mediaID, jpeg)
	return err
}

// TrialCopies are the copies kept of some of a run's pictures, by media ID.
func (s *Store) TrialCopies(ctx context.Context, run string, mediaIDs []string) (map[string][]byte, error) {
	rows, err := s.DB.Query(ctx, `SELECT media_id, copy FROM analysis.model_trial_pictures
		WHERE run = $1 AND media_id = ANY($2) AND copy IS NOT NULL`, run, mediaIDs)
	if err != nil {
		return nil, err
	}
	out := map[string][]byte{}
	var id string
	var b []byte
	_, err = pgx.ForEachRow(rows, []any{&id, &b}, func() error {
		out[id] = slices.Clone(b)
		return nil
	})
	return out, err
}

// TrialCopied are the pictures of a run that a copy is kept of, by media ID.
func (s *Store) TrialCopied(ctx context.Context, run string) (map[string]bool, error) {
	rows, err := s.DB.Query(ctx, `SELECT media_id FROM analysis.model_trial_pictures WHERE run = $1 AND copy IS NOT NULL`, run)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	out := map[string]bool{}
	for _, id := range ids {
		out[id] = true
	}
	return out, err
}

// ClearTrialCopies deletes the copies of a run's pictures. Everything else of
// the run stays.
func (s *Store) ClearTrialCopies(ctx context.Context, run string) (int64, error) {
	tag, err := s.DB.Exec(ctx, `UPDATE analysis.model_trial_pictures SET copy = NULL WHERE run = $1 AND copy IS NOT NULL`, run)
	return tag.RowsAffected(), err
}

// TrialPictureReadings lists a run's readings of pictures.
func (s *Store) TrialPictureReadings(ctx context.Context, run string) ([]TrialPictureReading, error) {
	rows, err := s.DB.Query(ctx, `SELECT way, pass, media_id, result FROM analysis.model_trial_picture_readings WHERE run = $1`, run)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (t TrialPictureReading, err error) {
		var b []byte
		if err = r.Scan(&t.Way, &t.Pass, &t.MediaID, &b); err != nil {
			return t, err
		}
		return t, json.Unmarshal(b, &t.Result)
	})
}
