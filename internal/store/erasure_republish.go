package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// D-098 E2: once an account's IDs are replaced, the contract records that
// named it are published again under its replacement, with a higher
// analysis_version (consumers keep the highest), and without its names
// (its analysis.accounts row is gone). Records still waiting in the outbox
// that name it are dropped first. Only records the contract carries are
// republished: results of fbs's own items stay in Postgres, as before.

// republishItems publishes again the current analysis of the items an
// erasure rewrote (keys). Each one is kept as a new version, a copy of the
// current one, so the stored versions and the published ones stay the same
// numbers; its entity mentions move to the new version. It returns how
// many were published.
func (s *Store) republishItems(ctx context.Context, tx pgx.Tx, keys []itemKey) (int64, error) {
	if len(keys) == 0 {
		return 0, nil
	}
	ats := make([]time.Time, len(keys))
	ids := make([]string, len(keys))
	for i, k := range keys {
		ats[i], ids[i] = k.createdAt, k.contentID
	}
	if _, err := tx.Exec(ctx, `DELETE FROM analysis.outbox WHERE topic = $1 AND key = ANY($2)`, topics.AnalysisResult, ids); err != nil {
		return 0, fmt.Errorf("republish: pending results: %w", err)
	}
	// The items read through the contract with a current analysis, and
	// their next version (after every one stored, audits included).
	rows, err := tx.Query(ctx, `SELECT a.created_at, a.content_id, a.version, analysis.next_version(greatest(ci.analysis_version,
			(SELECT max(x.version) FROM analysis.analyses x WHERE x.created_at = k.created_at AND x.content_id = k.content_id)))
		FROM unnest($1::timestamptz[], $2::text[]) AS k(created_at, content_id)
		JOIN analysis.content_items c ON c.created_at = k.created_at AND c.content_id = k.content_id AND c.content_version > 0
		JOIN analysis.analyses a ON a.created_at = k.created_at AND a.content_id = k.content_id AND a.is_current
		JOIN analysis.content_index ci ON ci.content_id = k.content_id`, ats, ids)
	if err != nil {
		return 0, fmt.Errorf("republish: current analyses: %w", err)
	}
	var cAts []time.Time
	var cIDs []string
	var olds, news []int32
	for rows.Next() {
		var at time.Time
		var id string
		var old, next int32
		if err := rows.Scan(&at, &id, &old, &next); err != nil {
			rows.Close()
			return 0, err
		}
		cAts, cIDs, olds, news = append(cAts, at), append(cIDs, id), append(olds, old), append(news, next)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(cIDs) == 0 {
		return 0, nil
	}
	for _, q := range []struct{ name, sql string }{
		// The version the record was published from stays, no longer
		// current; its copy, under the new number, is.
		{"old versions", `UPDATE analysis.analyses a SET is_current = false
			FROM unnest($1::timestamptz[], $2::text[], $3::int[], $4::int[]) AS k(created_at, content_id, v, nv)
			WHERE a.created_at = k.created_at AND a.content_id = k.content_id AND a.version = k.v`},
		{"new versions", `INSERT INTO analysis.analyses
			SELECT (jsonb_populate_record(NULL::analysis.analyses, to_jsonb(a) || jsonb_build_object('version', k.nv, 'is_current', true))).*
			FROM unnest($1::timestamptz[], $2::text[], $3::int[], $4::int[]) AS k(created_at, content_id, v, nv)
			JOIN analysis.analyses a ON a.created_at = k.created_at AND a.content_id = k.content_id AND a.version = k.v`},
		// Only the current version's mentions are kept.
		{"mentions", `UPDATE analysis.entity_mentions m SET version = k.nv
			FROM unnest($1::timestamptz[], $2::text[], $3::int[], $4::int[]) AS k(created_at, content_id, v, nv)
			WHERE m.created_at = k.created_at AND m.content_id = k.content_id`},
		{"index", `UPDATE analysis.content_index ci SET analysis_version = k.nv, updated_at = now()
			FROM unnest($1::timestamptz[], $2::text[], $3::int[], $4::int[]) AS k(created_at, content_id, v, nv)
			WHERE ci.content_id = k.content_id`},
	} {
		if _, err := tx.Exec(ctx, q.sql, cAts, cIDs, olds, news); err != nil {
			return 0, fmt.Errorf("republish: %s: %w", q.name, err)
		}
	}
	items, err := loadItems(ctx, tx, cAts, cIDs)
	if err != nil {
		return 0, err
	}
	var n int64
	for _, id := range cIDs {
		it, ok := items[id]
		if !ok {
			continue
		}
		published, err := s.publishCurrent(ctx, tx, &it)
		if err != nil {
			return n, err
		}
		if published {
			n++
		}
	}
	return n, nil
}

// republishMedia publishes again the analyses of the media files an
// erasure touched: those of the account (mediaIDs) and those held by the
// items it rewrote (itemIDs, whose author it may have been). Each gets its
// next version. Only what was published before: media announced through the
// contract, and those of fbs's own that were sent (FBSent).
// It returns how many were.
func (s *Store) republishMedia(ctx context.Context, tx pgx.Tx, mediaIDs, itemIDs []string) (int64, error) {
	if len(mediaIDs) == 0 && len(itemIDs) == 0 {
		return 0, nil
	}
	rows, err := tx.Query(ctx, `UPDATE analysis.media_analyses m SET version = analysis.next_version(m.version)
		FROM analysis.media_jobs j
		WHERE j.media_id = m.media_id AND (j.ack_format = $3 OR m.fb_result = $4) AND (m.media_id = ANY($1) OR m.owner_content_id = ANY($2))
		RETURNING `+mediaColumns, mediaIDs, itemIDs, core.AckContract, FBSent)
	if err != nil {
		return 0, fmt.Errorf("republish media: %w", err)
	}
	out, err := scanMedia(rows)
	if err != nil {
		return 0, fmt.Errorf("republish media: %w", err)
	}
	if len(out) == 0 {
		return 0, nil
	}
	keys := make([]string, len(out))
	for i := range out {
		keys[i] = publishedID(out[i].r.Job.MediaID)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM analysis.outbox WHERE topic = $1 AND key = ANY($2)`, topics.AnalysisMedia, keys); err != nil {
		return 0, fmt.Errorf("republish media: pending records: %w", err)
	}
	var n int64
	for i := range out {
		x := &out[i]
		if x.r.OwnerTime, err = ownerTime(ctx, tx, x.r.Job.OwnerContentID); err != nil {
			return 0, err
		}
		if x.r.Job.AckFormat == core.AckContract {
			err = publishMedia(ctx, tx, &x.r, x.version)
			n++
		} else {
			var outcome string
			if outcome, err = publishFB(ctx, tx, x.r, x.version); outcome == FBSent {
				n++
			}
		}
		if err != nil {
			return 0, err
		}
	}
	return n, nil
}
