package store

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// Outcomes of a second model's reading of an image.
const (
	CompareOK       = "ok"
	CompareInvalid  = "invalid"
	CompareCutShort = "cut_short"
	CompareRefused  = "refused"
	CompareTimeout  = "timeout"
)

// MediaComparison is one image read by two models (D-108): Reference is the
// answer that counts, Result the second model's (nil unless Outcome is ok).
type MediaComparison struct {
	MediaID         string
	Platform        string
	Kind            string
	Provider        string
	Model           string
	Outcome         string
	LatencyMS       int64
	PromptVersion   string
	TaxonomyVersion string
	ReferenceModel  string
	Reference       core.MediaResult
	Result          *core.MediaResult
}

// MediaCompared counts the images compared so far, by every model together.
func (s *Store) MediaCompared(ctx context.Context) (n int, err error) {
	err = s.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.media_comparisons`).Scan(&n)
	return n, err
}

// SaveMediaComparison keeps one comparison, unless max are kept already or
// the image's analysis is gone (erased meanwhile). It reports whether it was
// kept. Processes take turns, so max holds with several of them.
func (s *Store) SaveMediaComparison(ctx context.Context, c MediaComparison, max int) (saved bool, err error) {
	ref, err := json.Marshal(c.Reference)
	if err != nil {
		return false, err
	}
	var res []byte
	if c.Result != nil {
		if res, err = json.Marshal(c.Result); err != nil {
			return false, err
		}
	}
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('analysis.media_comparisons'))`); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO analysis.media_comparisons (media_id, model, provider, platform, kind, outcome, latency_ms,
				prompt_version, taxonomy_version, reference_model, reference, result)
			SELECT media_id, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12 FROM analysis.media_analyses
			WHERE media_id = $1 AND (SELECT count(*) FROM analysis.media_comparisons) < $13
			ON CONFLICT (media_id, model) DO NOTHING`,
			c.MediaID, c.Model, c.Provider, c.Platform, c.Kind, c.Outcome, c.LatencyMS, c.PromptVersion, c.TaxonomyVersion,
			c.ReferenceModel, ref, res, max)
		saved = tag.RowsAffected() == 1
		return err
	})
	return saved && err == nil, err
}

// MediaComparisons lists the comparisons for the report, oldest first; model
// "" is every model.
func (s *Store) MediaComparisons(ctx context.Context, model string) ([]MediaComparison, error) {
	rows, err := s.DB.Query(ctx, `SELECT media_id, platform, kind, provider, model, outcome, latency_ms, prompt_version, taxonomy_version,
			reference_model, reference, result
		FROM analysis.media_comparisons WHERE $1 = '' OR model = $1 ORDER BY compared_at, media_id`, model)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (c MediaComparison, err error) {
		var ref, res []byte
		if err = r.Scan(&c.MediaID, &c.Platform, &c.Kind, &c.Provider, &c.Model, &c.Outcome, &c.LatencyMS, &c.PromptVersion,
			&c.TaxonomyVersion, &c.ReferenceModel, &ref, &res); err != nil {
			return c, err
		}
		if err = json.Unmarshal(ref, &c.Reference); err != nil || res == nil {
			return c, err
		}
		c.Result = new(core.MediaResult)
		return c, json.Unmarshal(res, c.Result)
	})
}
