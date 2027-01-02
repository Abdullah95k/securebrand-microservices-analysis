package store

import (
	"context"
	"encoding/hex"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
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

// KeywordSync counts what a sync changed. Republished: keywords back on
// the list whose variants were published again; Tombstoned: keywords off
// the list whose published variants were withdrawn (a tombstone).
type KeywordSync struct {
	Added, Relisted, Unlisted int
	Republished, Tombstoned   int
}

// keywordInputHash is the SQL expression of a keyword's input hash for
// prompt version $1: the keyword, its group, its language and the prompt
// version. A keyword whose stored input_hash differs needs a run.
const keywordInputHash = `sha256(convert_to(k.keyword || E'\t' || k.grp || E'\t' || k.language || E'\t' || $1::text, 'UTF8'))`

// SyncKeywords makes analysis.keywords match the owner's list: new
// keywords are added, keywords back on the list are listed again (a
// changed spelling of the same ID is kept), and keywords no longer on it
// are marked unlisted. Nothing is deleted.
//
// On analysis.keyword_variants.v1 (compacted, keyed by keyword ID), a
// keyword that leaves the list after its variants were published gets a
// tombstone, and one that comes back has its current variants published
// again, in the same transaction (the outbox).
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
		// Published before and back on the list now.
		back, err := keywordIDs(ctx, tx, `SELECT keyword_id FROM analysis.keywords
			WHERE NOT listed AND version > 0 AND keyword_id = ANY($1) ORDER BY keyword_id`, ids)
		if err != nil {
			return err
		}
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
		rows, err = tx.Query(ctx, `UPDATE analysis.keywords SET listed = false, updated_at = now()
			WHERE listed AND NOT (keyword_id = ANY($1)) RETURNING keyword_id, version > 0`, ids)
		if err != nil {
			return err
		}
		var gone []string
		for rows.Next() {
			var id string
			var published bool
			if err := rows.Scan(&id, &published); err != nil {
				rows.Close()
				return err
			}
			out.Unlisted++
			if published {
				gone = append(gone, id)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range back {
			if err := publishKeywordVariants(ctx, tx, id); err != nil {
				return err
			}
		}
		for _, id := range gone {
			if _, err := tx.Exec(ctx, `INSERT INTO analysis.outbox (topic, key, type, payload) VALUES ($1, $2, $3, NULL)`,
				topics.AnalysisKeywordVariants, id, keywordVariantsType); err != nil {
				return err
			}
		}
		out.Republished, out.Tombstoned = len(back), len(gone)
		return nil
	})
	return out, err
}

// keywordVariantsType is the message type of analysis.keyword_variants.v1.
var keywordVariantsType = string((&analysisv1.KeywordVariants{}).ProtoReflect().Descriptor().FullName())

func keywordIDs(ctx context.Context, tx pgx.Tx, sql string, args ...any) ([]string, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// publishKeywordVariants writes a keyword's current variants (its latest
// run) to the outbox for analysis.keyword_variants.v1: the whole set, the
// latest record per keyword being the one that counts.
func publishKeywordVariants(ctx context.Context, tx pgx.Tx, id string) error {
	ev := &analysisv1.KeywordVariants{KeywordId: id}
	var hash []byte
	var version int
	var provider, model, pv string
	var at time.Time
	if err := tx.QueryRow(ctx, `SELECT keyword, grp, language, input_hash, version, coalesce(provider, ''), coalesce(model, ''),
			coalesce(prompt_version, ''), expanded_at
		FROM analysis.keywords WHERE keyword_id = $1`, id).Scan(&ev.Spelling, &ev.Group, &ev.Language, &hash, &version,
		&provider, &model, &pv, &at); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT v.variant_id, v.spelling, v.language, v.script, v.kind, v.confidence, v.ambiguous OR v.everyday_out
		FROM analysis.keyword_variants v
		WHERE v.keyword_id = $1 AND v.last_version = $2
		ORDER BY v.confidence DESC, v.variant_id`, id, version)
	if err != nil {
		return err
	}
	ev.Variants, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (*analysisv1.KeywordVariant, error) {
		var v analysisv1.KeywordVariant
		var kind string
		err := r.Scan(&v.KeywordId, &v.Spelling, &v.Language, &v.Script, &kind, &v.Confidence, &v.Ambiguous)
		v.Kind = variantKind(kind)
		return &v, err
	})
	if err != nil {
		return err
	}
	ev.EventId = uuid.Must(uuid.NewV7()).String()
	ev.InputHash = hex.EncodeToString(hash)
	ev.Version = uint32(version) // #nosec G115 -- a keyword's run count
	ev.GeneratedAt = timestamppb.New(at)
	ev.Provenance = &analysisv1.Provenance{Producer: Producer, ProducerVersion: ProducerVersion, Provider: provider,
		Model: model, PromptVersion: pv, Route: core.RouteKeywords, Lane: core.LaneRealtime,
		AnalyzedAt: ev.GeneratedAt, InputHash: ev.InputHash, AnalysisVersion: ev.Version, Purpose: "current"}
	return outbox(ctx, tx, topics.AnalysisKeywordVariants, id, ev)
}

// variantKind is a stored kind (dialect, arabizi, ...) as the contract's
// enum; a kind it doesn't know is OTHER.
func variantKind(kind string) analysisv1.VariantKind {
	if k, ok := analysisv1.VariantKind_value["VARIANT_KIND_"+strings.ToUpper(kind)]; ok && k != 0 {
		return analysisv1.VariantKind(k)
	}
	return analysisv1.VariantKind_VARIANT_KIND_OTHER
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
// keyword's version grows, its input hash, provider, model and prompt
// version are kept, and its lease and failures are cleared. A variant
// given again keeps its row and takes the new version; one no longer
// given keeps its last version. Each keyword's new set is published on
// analysis.keyword_variants.v1 in the same transaction (the outbox). It
// returns the keywords' new versions.
func (s *Store) WriteKeywordVariants(ctx context.Context, pv, provider, model string, variants map[string][]KeywordVariant) (map[string]int, error) {
	versions := make(map[string]int, len(variants))
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		for id, vs := range variants {
			var v int
			if err := tx.QueryRow(ctx, `UPDATE analysis.keywords k SET version = analysis.next_version(k.version), input_hash = `+keywordInputHash+`,
					provider = $4, model = $3, prompt_version = $1, expanded_at = now(), lease_until = NULL, tries = 0, next_try_at = NULL
				WHERE k.keyword_id = $2 RETURNING k.version`, pv, id, model, provider).Scan(&v); err != nil {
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
			if err := publishKeywordVariants(ctx, tx, id); err != nil {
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
