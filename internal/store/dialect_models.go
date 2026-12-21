package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// DialectModel is a trained dialect model (D-101 L2), kept in
// analysis.dialect_models and never deleted. Trained and Evaluation are
// counts only (JSON).
type DialectModel struct {
	ID                     int64
	CreatedAt              time.Time
	Source                 string
	WindowStart, WindowEnd time.Time
	Kinds, Classes         []string
	MaxN, MinDF, Bits      int
	Temperature            float64
	Features               int
	Trained, Evaluation    json.RawMessage
	RowsRead               int64
	Model                  []byte // nil in a listing
}

// SaveDialectModel keeps a model and gives its ID.
func (s *Store) SaveDialectModel(ctx context.Context, m DialectModel) (int64, error) {
	var id int64
	err := s.DB.QueryRow(ctx, `INSERT INTO analysis.dialect_models
		(source, window_start, window_end, kinds, classes, max_n, min_df, bits, temperature, features, trained, evaluation, rows_read, model)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14) RETURNING id`,
		m.Source, m.WindowStart, m.WindowEnd, m.Kinds, m.Classes, m.MaxN, m.MinDF, m.Bits, m.Temperature, m.Features,
		m.Trained, m.Evaluation, m.RowsRead, m.Model).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("save dialect model: %w", err)
	}
	return id, nil
}

const dialectModelCols = `id, created_at, source, window_start, window_end, kinds, classes, max_n, min_df, bits, temperature, features,
	trained, evaluation, rows_read`

func scanDialectModel(row pgx.Row, withModel bool) (DialectModel, error) {
	var m DialectModel
	dest := []any{&m.ID, &m.CreatedAt, &m.Source, &m.WindowStart, &m.WindowEnd, &m.Kinds, &m.Classes, &m.MaxN, &m.MinDF, &m.Bits,
		&m.Temperature, &m.Features, &m.Trained, &m.Evaluation, &m.RowsRead}
	if withModel {
		dest = append(dest, &m.Model)
	}
	err := row.Scan(dest...)
	return m, err
}

// DialectModels lists the newest models first, without the models
// themselves.
func (s *Store) DialectModels(ctx context.Context, limit int) ([]DialectModel, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+dialectModelCols+` FROM analysis.dialect_models ORDER BY id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DialectModel
	for rows.Next() {
		m, err := scanDialectModel(rows, false)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ErrNoDialectModel is no model kept (or none with the ID asked for).
var ErrNoDialectModel = errors.New("no dialect model")

// DialectModelByID gives a model with its classifier: the newest when id
// is 0.
func (s *Store) DialectModelByID(ctx context.Context, id int64) (DialectModel, error) {
	m, err := scanDialectModel(s.DB.QueryRow(ctx, `SELECT `+dialectModelCols+`, model FROM analysis.dialect_models
		WHERE $1 = 0 OR id = $1 ORDER BY id DESC LIMIT 1`, id), true)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, ErrNoDialectModel
	}
	return m, err
}

// DialectModelSize gives a kept model's encoded size in bytes, without
// reading it.
func (s *Store) DialectModelSize(ctx context.Context, id int64) (int64, error) {
	var n int64
	err := s.DB.QueryRow(ctx, `SELECT octet_length(model) FROM analysis.dialect_models WHERE id = $1`, id).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNoDialectModel
	}
	return n, err
}
