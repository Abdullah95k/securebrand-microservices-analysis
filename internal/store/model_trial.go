package store

import (
	"context"
	"encoding/json"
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
}

// SampleTextsEvenly draws up to n texts of each platform at random, among
// those the AI read on route that were published since a time: the same ones
// for the same seed, as long as no more are read. A post brings at most
// perThread of its comments. Read-only.
func (s *Store) SampleTextsEvenly(ctx context.Context, route string, since time.Time, n, perThread int, seed uint64) ([]core.Item, error) {
	rows, err := s.DB.Query(ctx, `
		SELECT created_at, content_id FROM (
			SELECT created_at, content_id, thread, nth, row_number() OVER (PARTITION BY platform ORDER BY md5(thread || $4), thread, nth) AS place
			FROM (
				SELECT a.created_at, a.content_id, c.platform, coalesce(c.thread_id, a.content_id) AS thread,
					row_number() OVER (PARTITION BY coalesce(c.thread_id, a.content_id) ORDER BY md5(a.content_id || $4), a.content_id) AS nth
				FROM analysis.analyses a
				JOIN analysis.content_items c ON c.created_at = a.created_at AND c.content_id = a.content_id
				WHERE a.is_current AND NOT a.refused AND a.route = $1 AND a.created_at >= $2 AND c.status = 'visible' AND c.text <> ''
			) t WHERE nth <= $5
		) u WHERE place <= $3
		ORDER BY md5(thread || $4), thread, nth`, route, since, n, strconv.FormatUint(seed, 10), perThread)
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
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		_, err := tx.CopyFrom(ctx, pgx.Identifier{"analysis", "model_trial_texts"},
			[]string{"run", "content_id", "created_at", "place", "route", "request"},
			pgx.CopyFromSlice(len(texts), func(i int) ([]any, error) {
				t := texts[i]
				return []any{run, t.ContentID, t.CreatedAt, t.Place, t.Route, t.Request}, nil
			}))
		return err
	})
}

// TrialTexts lists a run's texts by request and number: none, and the run is
// new. An erased text is gone from it.
func (s *Store) TrialTexts(ctx context.Context, run string) ([]TrialText, error) {
	rows, err := s.DB.Query(ctx, `SELECT content_id, created_at, place, route, request FROM analysis.model_trial_texts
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

// SaveTrialRequest keeps a request and the readings it gave, in place of an
// earlier try of the same request.
func (s *Store) SaveTrialRequest(ctx context.Context, run string, r TrialRequest, readings map[string]core.Result) error {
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
			// Not for a text erased meanwhile.
			if _, err := tx.Exec(ctx, `INSERT INTO analysis.model_trial_readings (run, way, pass, content_id, result)
				SELECT run, $2, $3, content_id, $5 FROM analysis.model_trial_texts WHERE run = $1 AND content_id = $4
				ON CONFLICT (run, way, pass, content_id) DO UPDATE SET result = excluded.result`, run, r.Way, r.Pass, id, b); err != nil {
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
		return t, json.Unmarshal(b, &t.Result)
	})
}

// TrialSpend is what all trials of models have cost so far.
func (s *Store) TrialSpend(ctx context.Context) (usd float64, err error) {
	err = s.DB.QueryRow(ctx, `SELECT coalesce(sum(cost_usd), 0) FROM analysis.model_trial_requests`).Scan(&usd)
	return usd, err
}
