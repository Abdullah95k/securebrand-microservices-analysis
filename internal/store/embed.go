package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// ErrNoVector means the database lacks the pgvector extension (or the
// right to create it): a superuser runs CREATE EXTENSION vector once.
var ErrNoVector = errors.New("store: the pgvector extension is missing; a superuser runs CREATE EXTENSION vector in the analysis database once")

// ErrOtherModel means analysis.embeddings holds another model's vectors:
// they are not comparable with the configured model's, and are never
// overwritten (the owner keeps all data). The role waits.
var ErrOtherModel = errors.New("store: analysis.embeddings holds another model's vectors")

// EnsureEmbeddings makes analysis.embeddings, its nearest-neighbour index
// and the agent view agent.item_embeddings, with vectors of dims values
// (pgvector's halfvec: 2 bytes a value). It is idempotent, and kept out of
// the migrations so a database without pgvector still migrates. An
// existing table of another length is an error, and so is one holding
// another model's vectors (ErrOtherModel; model "" skips that check): a new
// model needs its vectors made again, in a table of its own.
func (s *Store) EnsureEmbeddings(ctx context.Context, dims int, model string) error {
	if dims <= 0 || dims > 4000 {
		return fmt.Errorf("store: embedding length %d, want 1 to 4000", dims)
	}
	if err := s.ensureVector(ctx); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		// One process at a time, so two starting roles don't race.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('analysis.embeddings'))`); err != nil {
			return err
		}
		var typmod *int
		if err := tx.QueryRow(ctx, `SELECT a.atttypmod FROM pg_attribute a
			WHERE a.attrelid = to_regclass('analysis.embeddings') AND a.attname = 'embedding' AND NOT a.attisdropped`).Scan(&typmod); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if typmod != nil {
			if *typmod != dims {
				return fmt.Errorf("store: analysis.embeddings holds vectors of %d values, the model gives %d: make them again under a new table", *typmod, dims)
			}
			if model == "" {
				return nil
			}
			var other string
			err := tx.QueryRow(ctx, `SELECT model FROM analysis.embeddings WHERE model <> $1 LIMIT 1`, model).Scan(&other)
			if err == nil {
				return fmt.Errorf("%w (%s, not %s): keep them; the new model's vectors need a table of their own", ErrOtherModel, other, model)
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			return nil
		}
		d := strconv.Itoa(dims)
		for _, q := range []string{
			`CREATE TABLE analysis.embeddings (
				content_id  text PRIMARY KEY,
				created_at  timestamptz NOT NULL,
				platform    text NOT NULL,
				source_id   text,
				kind        text NOT NULL,
				model       text NOT NULL,
				embedding   halfvec(` + d + `) NOT NULL,
				embedded_at timestamptz NOT NULL DEFAULT now()
			)`,
			// Nearest neighbours by cosine distance (vectors are normalised).
			`CREATE INDEX embeddings_hnsw_idx ON analysis.embeddings USING hnsw (embedding halfvec_cosine_ops)`,
			// A client's agent sees the vectors of the items it may read
			// (as agent.items): nearest items with
			//   ORDER BY embedding <=> (SELECT embedding FROM agent.item_embeddings WHERE content_id = $1)
			`CREATE VIEW agent.item_embeddings WITH (security_barrier) AS
			SELECT e.content_id, e.created_at, e.platform, e.source_id, e.kind, e.model, e.embedding
			FROM analysis.embeddings e
			WHERE EXISTS (SELECT 1 FROM analysis.client_roles r JOIN analysis.client_sources cs ON cs.client_id = r.client_id
			                 WHERE r.role_name = current_user AND cs.source_id = e.source_id) OR EXISTS (
			      SELECT 1 FROM analysis.entity_mentions m
			      WHERE m.content_id = e.content_id AND m.created_at = e.created_at
			        AND EXISTS (SELECT 1 FROM analysis.client_roles r JOIN analysis.client_entities ce ON ce.client_id = r.client_id
			                 WHERE r.role_name = current_user AND ce.entity_id = m.entity_id))`,
			// Agent roles made before the view.
			`DO $$
			DECLARE r text;
			BEGIN
			  FOR r IN SELECT role_name FROM analysis.client_roles JOIN pg_roles ON rolname = role_name LOOP
			    EXECUTE format('GRANT SELECT ON agent.item_embeddings TO %I', r);
			  END LOOP;
			END $$`,
		} {
			if _, err := tx.Exec(ctx, q); err != nil {
				return err
			}
		}
		return nil
	})
}

// ensureVector makes the pgvector extension when it isn't there yet;
// ErrNoVector when this role may not, or the server doesn't have it.
func (s *Store) ensureVector(ctx context.Context) error {
	var have bool
	if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'vector')`).Scan(&have); err != nil {
		return err
	}
	if have {
		return nil
	}
	if _, err := s.DB.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS vector`); err != nil {
		var pg *pgconn.PgError
		if errors.As(err, &pg) && (pg.Code == "42501" || pg.Code == "0A000" || pg.Code == "58P01") {
			// No right to create it, or not installed on the server.
			return fmt.Errorf("%w (%s)", ErrNoVector, pg.Message)
		}
		return err
	}
	return nil
}

// EmbedJob is a queued item and the text to embed.
type EmbedJob struct {
	ContentID string
	CreatedAt time.Time
	Platform  string
	SourceID  string
	Kind      string
	Text      string
	// Spans are the tagged people's names in Text (content_items.tag_spans),
	// for analysis.privacy.mask_tagged_users when the text goes out.
	Spans []textnorm.Span
}

// ClaimEmbeds leases up to limit queued items with their stored text: the
// new ones first, the longest waiting of them first, then the old ones
// (embed_queue.old), the newest published first; with skipOld no old one,
// which then waits in the queue until that is off again; with
// EmbedSkipComments no comment in the same way. An item without
// text any more (redacted, or gone) comes back with an empty Text:
// DropEmbeds removes it.
func (s *Store) ClaimEmbeds(ctx context.Context, limit int, lease time.Duration, skipOld bool) ([]EmbedJob, error) {
	out, err := s.claimEmbeds(ctx, `NOT old`, `enqueued_at`, limit, lease)
	if err != nil || skipOld || len(out) >= limit {
		return out, err
	}
	old, err := s.claimEmbeds(ctx, `old`, `created_at DESC`, limit-len(out), lease)
	if err != nil && len(out) > 0 {
		return out, nil // the new ones are claimed: they go now
	}
	return append(out, old...), err
}

// embedKinds leaves the comments out of a look at the queue when they get no
// embedding, by the indexes of migration 00074.
func (s *Store) embedKinds() string {
	if s.EmbedSkipComments {
		return ` AND content_id NOT LIKE '%:comment:%'`
	}
	return ""
}

func (s *Store) claimEmbeds(ctx context.Context, which, order string, limit int, lease time.Duration) ([]EmbedJob, error) {
	rows, err := s.DB.Query(ctx, `
		WITH c AS (
			SELECT content_id FROM analysis.embed_queue
			WHERE `+which+s.embedKinds()+` AND (lease_until IS NULL OR lease_until < now())
			ORDER BY `+order+` LIMIT $1 FOR UPDATE SKIP LOCKED),
		q AS (
			UPDATE analysis.embed_queue e SET lease_until = now() + make_interval(secs => $2), tries = e.tries + 1
			FROM c WHERE e.content_id = c.content_id
			RETURNING e.content_id, e.created_at)
		SELECT q.content_id, q.created_at, coalesce(i.platform, ''), coalesce(i.source_id, ''), coalesce(i.kind, ''),
		       CASE WHEN i.status = 'redacted' THEN '' ELSE coalesce(i.text, '') END, coalesce(i.tag_spans, '{}')
		FROM q LEFT JOIN analysis.content_items i ON i.created_at = q.created_at AND i.content_id = q.content_id`,
		limit, lease.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EmbedJob
	for rows.Next() {
		var j EmbedJob
		var spans []int32
		if err := rows.Scan(&j.ContentID, &j.CreatedAt, &j.Platform, &j.SourceID, &j.Kind, &j.Text, &spans); err != nil {
			return nil, err
		}
		j.Spans = textnorm.IntsToSpans(spans)
		out = append(out, j)
	}
	return out, rows.Err()
}

// Embedding is an item's vector, by the model that made it.
type Embedding struct {
	Job    EmbedJob
	Model  string
	Vector []float32
}

// WriteEmbeddings stores vectors (replacing an item's earlier one) and
// takes their items off the queue, in one transaction. An account erased
// meanwhile gives way to its replacement, and an item no longer stored
// under its ID (refilePosts, eraseAccountPost) gets none.
func (s *Store) WriteEmbeddings(ctx context.Context, es []Embedding) error {
	if len(es) == 0 {
		return nil
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		ids := make([]string, 0, 2*len(es))
		for _, e := range es {
			ids = append(ids, e.Job.SourceID, core.PostAccount(e.Job.ContentID))
		}
		sup, err := s.suppressions(ctx, tx, ids)
		if err != nil {
			return err
		}
		b := &pgx.Batch{}
		for _, e := range es {
			j := e.Job
			if _, ok := sup[core.PostAccount(j.ContentID)]; ok {
				continue // erased with its account
			}
			if rep, ok := sup[j.SourceID]; ok {
				j.SourceID = rep
			}
			b.Queue(`INSERT INTO analysis.embeddings (content_id, created_at, platform, source_id, kind, model, embedding)
				SELECT $1::text, $2::timestamptz, $3::text, NULLIF($4::text, ''), $5::text, $6::text, $7::halfvec
				WHERE EXISTS (SELECT 1 FROM analysis.content_index WHERE content_id = $1)
				ON CONFLICT (content_id) DO UPDATE SET created_at = EXCLUDED.created_at, platform = EXCLUDED.platform,
					source_id = EXCLUDED.source_id, kind = EXCLUDED.kind, model = EXCLUDED.model,
					embedding = EXCLUDED.embedding, embedded_at = now()`,
				j.ContentID, j.CreatedAt, j.Platform, j.SourceID, j.Kind, e.Model, VectorLiteral(e.Vector))
			b.Queue(`DELETE FROM analysis.embed_queue WHERE content_id = $1`, j.ContentID)
		}
		return tx.SendBatch(ctx, b).Close()
	})
}

// DropEmbeds takes items off the queue without a vector (no text to
// embed), and removes any vector they had.
func (s *Store) DropEmbeds(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM analysis.embed_queue WHERE content_id = ANY($1)`, ids); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM analysis.embeddings WHERE content_id = ANY($1)`, ids)
		return err
	})
}

// ReleaseEmbeds puts claimed items back after a failed request, due again
// after delay.
func (s *Store) ReleaseEmbeds(ctx context.Context, ids []string, delay time.Duration) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := s.DB.Exec(ctx, `UPDATE analysis.embed_queue SET lease_until = now() + make_interval(secs => $2) WHERE content_id = ANY($1)`,
		ids, delay.Seconds())
	return err
}

// EmbedQueue counts the items waiting to be embedded: the new ones and the
// old ones (embed_queue.old), without the comments when they get none
// (EmbedSkipComments).
func (s *Store) EmbedQueue(ctx context.Context) (fresh, old int64, err error) {
	err = s.DB.QueryRow(ctx, `SELECT (SELECT count(*) FROM analysis.embed_queue WHERE NOT old`+s.embedKinds()+`),
		(SELECT count(*) FROM analysis.embed_queue WHERE old`+s.embedKinds()+`)`).Scan(&fresh, &old)
	return fresh, old, err
}

// VectorLiteral writes a vector as pgvector's text form, "[0.1,-0.2,...]".
func VectorLiteral(v []float32) string {
	var b strings.Builder
	b.Grow(len(v) * 10)
	b.WriteByte('[')
	for i, x := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(x), 'g', 7, 32))
	}
	b.WriteByte(']')
	return b.String()
}

// RecordCall logs an answered call that isn't an analysis (the embed
// role's calls to an outside provider) as a done provider request, so the
// day's spend and the route's budget line count it. Failed calls cost
// nothing and aren't logged.
func (s *Store) RecordCall(ctx context.Context, r RequestRow, out RequestOutcome) error {
	hashes := r.InputHashes
	if hashes == nil {
		hashes = make([][]byte, len(r.ContentIDs))
		for i := range hashes {
			hashes[i] = []byte{}
		}
	}
	_, err := s.DB.Exec(ctx, `INSERT INTO analysis.provider_requests (request_id, route, lane, provider, model, items,
			content_ids, input_hashes, status, fallback, est_cost_usd, est_max_usd, completed_at, input_tokens, output_tokens,
			cache_read_tokens, cache_write_tokens, cost_usd, latency_ms)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'done', false, $9, $9, now(), $10, $11, $12, $13, $14, $15)`,
		r.ID, r.Route, r.Lane, r.Provider, r.Model, len(r.ContentIDs), r.ContentIDs, hashes, r.EstCostUSD,
		out.Usage[0], out.Usage[1], out.Usage[2], out.Usage[3], out.CostUSD, out.LatencyMS)
	return err
}
