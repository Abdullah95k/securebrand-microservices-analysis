package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// Keyword is one keyword of the owner's list (analysis.keywords).
type Keyword struct {
	// ID is contracts.KeywordID(Group, Language, Keyword).
	ID       string
	Keyword  string
	Group    string
	Language string
}

// KeywordVariant is one variant of a keyword, as stored.
type KeywordVariant struct {
	ID         string
	Spelling   string
	Language   string
	Script     string
	Kind       string
	Confidence float64
	Ambiguous  bool
}

// KeywordSync counts what a sync changed.
type KeywordSync struct {
	Added, Relisted, Unlisted int
}

// keywordInputHash is the SQL expression of a keyword's input hash for
// prompt version $1: the keyword, its group, its language and the prompt
// version. A keyword whose stored input_hash differs needs a run.
const keywordInputHash = `sha256(convert_to(k.keyword || E'\t' || k.grp || E'\t' || k.language || E'\t' || $1::text, 'UTF8'))`

// SyncKeywords makes analysis.keywords match the owner's list: new
// keywords are added, keywords back on the list are listed again (a
// changed spelling of the same ID is kept), and keywords no longer on it
// are marked unlisted. Nothing is deleted.
func (s *Store) SyncKeywords(ctx context.Context, list []Keyword) (KeywordSync, error) {
	var out KeywordSync
	ids := make([]string, len(list))
	kws := make([]string, len(list))
	groups := make([]string, len(list))
	langs := make([]string, len(list))
	for i, k := range list {
		ids[i], kws[i], groups[i], langs[i] = k.ID, k.Keyword, k.Group, k.Language
	}
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `INSERT INTO analysis.keywords AS k (keyword_id, keyword, grp, language)
			SELECT * FROM unnest($1::text[], $2::text[], $3::text[], $4::text[])
			ON CONFLICT (keyword_id) DO UPDATE SET listed = true, keyword = EXCLUDED.keyword, updated_at = now()
			WHERE NOT k.listed OR k.keyword <> EXCLUDED.keyword
			RETURNING xmax = 0`, ids, kws, groups, langs)
		if err != nil {
			return err
		}
		for rows.Next() {
			var inserted bool
			if err := rows.Scan(&inserted); err != nil {
				rows.Close()
				return err
			}
			if inserted {
				out.Added++
			} else {
				out.Relisted++
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE analysis.keywords SET listed = false, updated_at = now()
			WHERE listed AND NOT (keyword_id = ANY($1))`, ids)
		out.Unlisted = int(tag.RowsAffected())
		return err
	})
	return out, err
}

// ClaimKeywords leases up to limit listed keywords that need a run for
// prompt version pv (never run, or run with another input) and are not
// waiting after a failure.
func (s *Store) ClaimKeywords(ctx context.Context, pv string, limit int, lease time.Duration) ([]Keyword, error) {
	rows, err := s.DB.Query(ctx, `UPDATE analysis.keywords u SET lease_until = now() + make_interval(secs => $3)
		WHERE u.keyword_id IN (
			SELECT k.keyword_id FROM analysis.keywords k
			WHERE k.listed AND (k.lease_until IS NULL OR k.lease_until < now()) AND (k.next_try_at IS NULL OR k.next_try_at <= now())
				AND k.input_hash IS DISTINCT FROM `+keywordInputHash+`
			ORDER BY k.first_listed_at, k.keyword_id LIMIT $2 FOR UPDATE SKIP LOCKED)
		RETURNING u.keyword_id, u.keyword, u.grp, u.language`, pv, limit, lease.Seconds())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Keyword, error) {
		var k Keyword
		err := r.Scan(&k.ID, &k.Keyword, &k.Group, &k.Language)
		return k, err
	})
}

// WriteKeywordVariants stores one run's variants for each keyword in
// variants (by keyword ID; an empty list is a run that found none): the
// keyword's version grows, its input hash, model and prompt version are
// kept, and its lease and failures are cleared. A variant given again
// keeps its row and takes the new version; one no longer given keeps its
// last version. It returns the keywords' new versions.
func (s *Store) WriteKeywordVariants(ctx context.Context, pv, model string, variants map[string][]KeywordVariant) (map[string]int, error) {
	versions := make(map[string]int, len(variants))
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		for id, vs := range variants {
			var v int
			if err := tx.QueryRow(ctx, `UPDATE analysis.keywords k SET version = k.version + 1, input_hash = `+keywordInputHash+`,
					model = $3, prompt_version = $1, expanded_at = now(), lease_until = NULL, tries = 0, next_try_at = NULL
				WHERE k.keyword_id = $2 RETURNING k.version`, pv, id, model).Scan(&v); err != nil {
				return err
			}
			versions[id] = v
			b := &pgx.Batch{}
			for _, x := range vs {
				b.Queue(`INSERT INTO analysis.keyword_variants (keyword_id, variant_id, spelling, language, script, kind, confidence,
						ambiguous, first_version, last_version)
					VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9)
					ON CONFLICT (keyword_id, variant_id) DO UPDATE SET spelling = EXCLUDED.spelling, language = EXCLUDED.language,
						script = EXCLUDED.script, kind = EXCLUDED.kind, confidence = EXCLUDED.confidence,
						ambiguous = EXCLUDED.ambiguous, last_version = EXCLUDED.last_version`,
					id, x.ID, x.Spelling, x.Language, x.Script, x.Kind, x.Confidence, x.Ambiguous, v)
			}
			if err := tx.SendBatch(ctx, b).Close(); err != nil {
				return err
			}
		}
		return nil
	})
	return versions, err
}

// FailKeywords counts a failed run for each keyword and makes it wait
// before the next: 10 minutes, doubling, at most a day.
func (s *Store) FailKeywords(ctx context.Context, ids []string) error {
	_, err := s.DB.Exec(ctx, `UPDATE analysis.keywords SET tries = tries + 1, lease_until = NULL,
		next_try_at = now() + make_interval(secs => least(86400, 600 * power(2, tries)))
		WHERE keyword_id = ANY($1)`, ids)
	return err
}

// ReleaseKeywords gives leased keywords back without counting a failure
// (the budget was reached, or the provider was down).
func (s *Store) ReleaseKeywords(ctx context.Context, ids []string) error {
	_, err := s.DB.Exec(ctx, `UPDATE analysis.keywords SET lease_until = NULL WHERE keyword_id = ANY($1)`, ids)
	return err
}

// KeywordCounts returns the listed keywords and those of them still
// needing a run for prompt version pv.
func (s *Store) KeywordCounts(ctx context.Context, pv string) (listed, pending int64, err error) {
	err = s.DB.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE k.input_hash IS DISTINCT FROM `+keywordInputHash+`)
		FROM analysis.keywords k WHERE k.listed`, pv).Scan(&listed, &pending)
	return listed, pending, err
}

// CurrentKeywordVariants returns a keyword's variants from its latest run,
// the most confident first.
func (s *Store) CurrentKeywordVariants(ctx context.Context, keywordID string) ([]KeywordVariant, error) {
	rows, err := s.DB.Query(ctx, `SELECT v.variant_id, v.spelling, v.language, v.script, v.kind, v.confidence, v.ambiguous
		FROM analysis.keyword_variants v JOIN analysis.keywords k USING (keyword_id)
		WHERE v.keyword_id = $1 AND v.last_version = k.version
		ORDER BY v.confidence DESC, v.variant_id`, keywordID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (KeywordVariant, error) {
		var v KeywordVariant
		var conf float32
		err := r.Scan(&v.ID, &v.Spelling, &v.Language, &v.Script, &v.Kind, &conf, &v.Ambiguous)
		v.Confidence = float64(conf)
		return v, err
	})
}
