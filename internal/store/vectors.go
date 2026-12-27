package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Vectors for every text (analysis.vectors, docs/design/text-vectors.md): what
// the job keeps here is how far it is and what it has paid.

// VectorSource is how far the vectors of one kind of text are, for a model and
// a length.
type VectorSource struct {
	Source, Model string
	Dims          int
	// NewFrom: texts written to ClickHouse before it are looked at. NewTo is
	// the end of the window under way (zero: none), NewAfter the last hash
	// looked at in it.
	NewFrom, NewTo time.Time
	NewAfter       string
	// Month, Platform and After are where the search for older texts is.
	Month           time.Time
	Platform, After string
	OldDone         bool
}

// AloneOnVectors is AloneOnHolds for the job that makes the vectors.
func (s *Store) AloneOnVectors(ctx context.Context, fn func() error) (ran bool, err error) {
	return s.alone(ctx, "analysis.vectors", fn)
}

// OpenVectorSource gives how far a source is. A new one begins now: what is
// written from now on is new, the rest is older.
func (s *Store) OpenVectorSource(ctx context.Context, source, model string, dims int, now time.Time) (VectorSource, error) {
	v := VectorSource{Source: source, Model: model, Dims: dims}
	now = now.UTC()
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.vector_sources (source, model, dims, new_from, month) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT DO NOTHING`, source, model, dims, now, time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)); err != nil {
		return v, fmt.Errorf("vectors: %w", err)
	}
	var to *time.Time
	var after []byte
	if err := s.DB.QueryRow(ctx, `SELECT new_from, new_to, new_after, month, platform, after_id, old_done_at IS NOT NULL
		FROM analysis.vector_sources WHERE source = $1 AND model = $2 AND dims = $3`, source, model, dims).
		Scan(&v.NewFrom, &to, &after, &v.Month, &v.Platform, &v.After, &v.OldDone); err != nil {
		return v, fmt.Errorf("vectors: %w", err)
	}
	if to != nil {
		v.NewTo = *to
	}
	v.NewAfter = string(after)
	return v, nil
}

// SaveVectorSource keeps how far a source is.
func (s *Store) SaveVectorSource(ctx context.Context, v VectorSource) error {
	var to *time.Time
	if !v.NewTo.IsZero() {
		to = &v.NewTo
	}
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.vector_sources SET new_from = $4, new_to = $5, new_after = $6, month = $7, platform = $8, after_id = $9,
			old_done_at = CASE WHEN $10 THEN coalesce(old_done_at, now()) END WHERE source = $1 AND model = $2 AND dims = $3`,
		v.Source, v.Model, v.Dims, v.NewFrom, to, []byte(v.NewAfter), v.Month, v.Platform, v.After, v.OldDone); err != nil {
		return fmt.Errorf("vectors: %w", err)
	}
	return nil
}

// VectorPaid is what requests for vectors came to.
type VectorPaid struct {
	Requests, Texts, Tokens int64
	USD                     float64
}

// VectorDay gives the day of a time in the service's time zone, as its first
// moment, and what the vectors have cost on it, all models together.
func (s *Store) VectorDay(ctx context.Context, now time.Time) (day time.Time, usd float64, err error) {
	y, m, d := now.In(s.Loc).Date()
	day = time.Date(y, m, d, 0, 0, 0, 0, s.Loc)
	if err := s.DB.QueryRow(ctx, "SELECT coalesce(sum(usd), 0) FROM analysis.vector_days WHERE day = $1", day.Format(time.DateOnly)).Scan(&usd); err != nil {
		return day, 0, fmt.Errorf("vectors: %w", err)
	}
	return day, usd, nil
}

// AddVectorPaid adds to what a model has cost on a day.
func (s *Store) AddVectorPaid(ctx context.Context, day time.Time, model string, p VectorPaid) error {
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.vector_days AS d (day, model, requests, texts, tokens, usd) VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (day, model) DO UPDATE SET requests = d.requests + excluded.requests, texts = d.texts + excluded.texts,
			tokens = d.tokens + excluded.tokens, usd = d.usd + excluded.usd`,
		day.In(s.Loc).Format(time.DateOnly), model, p.Requests, p.Texts, p.Tokens, p.USD); err != nil {
		return fmt.Errorf("vectors: %w", err)
	}
	return nil
}

// alone runs fn while no other replica does it; false: one does. The lock
// belongs to a transaction that does nothing else, as PgBouncer hands a
// session's connection on between its transactions.
func (s *Store) alone(ctx context.Context, lock string, fn func() error) (ran bool, err error) {
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(hashtext($1))", lock).Scan(&ran); err != nil || !ran {
			return err
		}
		return fn()
	})
	return ran, err
}
