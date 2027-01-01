package store

import (
	"context"
	"fmt"
)

// LocationReread is how far a reading of the accounts' newest records from
// ClickHouse has come (analysis.location.reread): by platform, in each by
// account ID.
type LocationReread struct {
	Run        int
	Platform   string // its code; "" before the first look
	After      string // the last account looked at
	Accounts   int64
	Stated     int64 // of them, with something stated
	Stored     int64 // of them, written here
	Unreadable int64 // of them, with a record that can't be read
	Done       bool
}

// AloneOnLocationReread runs fn unless another pod does.
func (s *Store) AloneOnLocationReread(ctx context.Context, fn func() error) (ran bool, err error) {
	return s.alone(ctx, "analysis.location_reread", fn)
}

// OpenLocationReread gives the reading of a number, and begins it when it is new.
func (s *Store) OpenLocationReread(ctx context.Context, run int) (LocationReread, error) {
	r := LocationReread{Run: run}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.location_rereads (run) VALUES ($1) ON CONFLICT DO NOTHING`, run); err != nil {
		return r, fmt.Errorf("accounts' records: %w", err)
	}
	if err := s.DB.QueryRow(ctx, `SELECT platform, after_id, accounts, stated, stored, unreadable, done_at IS NOT NULL
		FROM analysis.location_rereads WHERE run = $1`, run).
		Scan(&r.Platform, &r.After, &r.Accounts, &r.Stated, &r.Stored, &r.Unreadable, &r.Done); err != nil {
		return r, fmt.Errorf("accounts' records: %w", err)
	}
	return r, nil
}

// SaveLocationReread keeps how far a reading has come.
func (s *Store) SaveLocationReread(ctx context.Context, r LocationReread) error {
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.location_rereads SET platform = $2, after_id = $3, accounts = $4, stated = $5, stored = $6, unreadable = $7,
			done_at = CASE WHEN $8 THEN coalesce(done_at, now()) END WHERE run = $1`,
		r.Run, r.Platform, r.After, r.Accounts, r.Stated, r.Stored, r.Unreadable, r.Done); err != nil {
		return fmt.Errorf("accounts' records: %w", err)
	}
	return nil
}
