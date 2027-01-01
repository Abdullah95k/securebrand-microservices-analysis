package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/marks"
)

// TrialStored is the way (TrialReading) of what the service itself had read
// in a comment when it was drawn for a person to mark.
const TrialStored = "stored"

// SaveMarkTexts keeps the comments of a new run that a person marks, and what
// the service has read in them: its own reading may be replaced or dropped
// later.
func (s *Store) SaveMarkTexts(ctx context.Context, run string, texts []TrialText) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := saveTrialTexts(ctx, tx, run, texts); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO analysis.model_trial_readings (run, way, pass, content_id, result)
			SELECT t.run, $2, 1, t.content_id, a.result FROM analysis.model_trial_texts t
			JOIN analysis.analyses a ON a.created_at = t.created_at AND a.content_id = t.content_id AND a.is_current AND NOT a.refused
			WHERE t.run = $1`, run, TrialStored)
		return err
	})
}

// PersonMark is a person's mark of a run's comment.
type PersonMark struct {
	ContentID string
	Again     bool
	marks.Mark
	MarkedAt time.Time
}

// SavePersonMarks keeps marks; a comment marked before gets the new one. It
// returns how many are kept: none for a comment erased meanwhile.
func (s *Store) SavePersonMarks(ctx context.Context, run string, ms []PersonMark) (int, error) {
	n := 0
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		for _, m := range ms {
			tag, err := tx.Exec(ctx, `INSERT INTO analysis.person_marks (run, content_id, again, mood, advertising, spam, insult, hate, sarcasm, names)
				SELECT run, content_id, $3, $4, $5, $6, $7, $8::boolean, $9::boolean, $10::boolean FROM analysis.model_trial_texts WHERE run = $1 AND content_id = $2
				ON CONFLICT (run, content_id, again) DO UPDATE SET mood = excluded.mood, advertising = excluded.advertising,
					spam = excluded.spam, insult = excluded.insult, hate = excluded.hate, sarcasm = excluded.sarcasm, names = excluded.names, marked_at = now()`,
				run, m.ContentID, m.Again, m.Mood, m.Advertising, m.Spam, m.Insult, m.Hate, m.Sarcasm, m.Names)
			if err != nil {
				return err
			}
			n += int(tag.RowsAffected())
		}
		return nil
	})
	return n, err
}

// PersonMarks lists a run's marks.
func (s *Store) PersonMarks(ctx context.Context, run string) ([]PersonMark, error) {
	rows, err := s.DB.Query(ctx, `SELECT content_id, again, mood, advertising, spam, insult, hate, sarcasm, names, marked_at FROM analysis.person_marks
		WHERE run = $1 ORDER BY content_id, again`, run)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (m PersonMark, err error) {
		return m, r.Scan(&m.ContentID, &m.Again, &m.Mood, &m.Advertising, &m.Spam, &m.Insult, &m.Hate, &m.Sarcasm, &m.Names, &m.MarkedAt)
	})
}
