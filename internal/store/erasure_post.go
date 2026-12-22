package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// accountPost is what eraseAccountPost changed, for eraseAccount to publish
// again and to work the rollups out again.
type accountPost struct {
	days     []time.Time // the deleted post's creation time
	comments []itemKey   // the comments moved
	media    []string    // the analysed files moved
}

// eraseAccountPost erases what was filed as a post under an erased
// account's own number (core.AccountPost: fbs, until 22 December 2026; 2 of
// 122,432 posts in November). Its ID names the account, and no real post
// has it, so the post goes, with its analysis, as fbs deletes it. The
// comments on it are other people's: they stay, with their analysis, under
// rep (core.ErasedPost, the ID fbs sends them again under) as their post,
// and so do its files. Held comments are moved by replaceHolds.
func eraseAccountPost(ctx context.Context, tx pgx.Tx, post, rep string, stats map[string]int64) (accountPost, error) {
	var out accountPost
	exec := func(name, q string, args ...any) error {
		tag, err := tx.Exec(ctx, q, args...)
		if err != nil {
			return fmt.Errorf("erase account post: %s: %w", name, err)
		}
		if name != "" {
			stats[name] += tag.RowsAffected()
		}
		return nil
	}
	rows, err := tx.Query(ctx, `DELETE FROM analysis.content_index WHERE content_id = $1 RETURNING created_at`, post)
	if err != nil {
		return out, err
	}
	if out.days, err = pgx.CollectRows(rows, pgx.RowTo[time.Time]); err != nil {
		return out, err
	}
	for _, at := range out.days {
		if err := exec("account_posts", `DELETE FROM analysis.content_items WHERE created_at = $1 AND content_id = $2`, at, post); err != nil {
			return out, err
		}
		if err := exec("account_post_analyses", `DELETE FROM analysis.analyses WHERE created_at = $1 AND content_id = $2`, at, post); err != nil {
			return out, err
		}
		var hasEmbeddings bool
		if err := tx.QueryRow(ctx, `SELECT to_regclass('analysis.embeddings') IS NOT NULL`).Scan(&hasEmbeddings); err != nil {
			return out, err
		}
		if hasEmbeddings {
			if err := exec("", `DELETE FROM analysis.embeddings WHERE content_id = $1`, post); err != nil {
				return out, err
			}
		}
		for _, q := range []string{
			`DELETE FROM analysis.entity_mentions WHERE content_id = $1`,
			`DELETE FROM analysis.analysis_queue WHERE content_id = $1`,
			`DELETE FROM analysis.dead_letters WHERE content_id = $1`,
			`DELETE FROM analysis.embed_queue WHERE content_id = $1`,
			`UPDATE analysis.entity_candidates SET examples = array_remove(examples, $1) WHERE $1 = ANY(examples)`,
		} {
			if err := exec("", q, post); err != nil {
				return out, err
			}
		}
		// The log of requests names their items, in prompt order: the place
		// stays.
		if err := exec("", `UPDATE analysis.provider_requests SET content_ids = array_replace(content_ids, $1, $2)
			WHERE $1 = ANY(content_ids)`, post, rep); err != nil {
			return out, err
		}
		if err := exec("", `DELETE FROM analysis.outbox WHERE topic = $1 AND key = $2`, topics.AnalysisResult, post); err != nil {
			return out, err
		}
	}

	rows, err = tx.Query(ctx, `UPDATE analysis.content_items SET thread_id = $2,
			parent_id = CASE WHEN parent_id = $1 THEN $2 ELSE parent_id END
		WHERE thread_id = $1 RETURNING created_at, content_id`, post, rep)
	if err != nil {
		return out, err
	}
	out.comments, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (itemKey, error) {
		var k itemKey
		err := r.Scan(&k.createdAt, &k.contentID)
		return k, err
	})
	if err != nil {
		return out, err
	}
	stats["account_post_comments"] += int64(len(out.comments))
	for _, q := range []string{
		`UPDATE analysis.analysis_queue SET thread_id = $2 WHERE thread_id = $1`,
		`UPDATE analysis.comment_ranks SET post_id = $2 WHERE post_id = $1`,
		`WITH d AS (DELETE FROM analysis.comment_rank_todo WHERE post_id = $1 RETURNING since)
			INSERT INTO analysis.comment_rank_todo (post_id, since) SELECT $2, since FROM d ON CONFLICT (post_id) DO NOTHING`,
	} {
		if err := exec("", q, post, rep); err != nil {
			return out, err
		}
	}

	if err := exec("account_post_media", `UPDATE analysis.media_jobs SET owner_content_id = $2 WHERE owner_content_id = $1`, post, rep); err != nil {
		return out, err
	}
	if err := exec("", `UPDATE analysis.face_media SET owner_content_id = $2 WHERE owner_content_id = $1`, post, rep); err != nil {
		return out, err
	}
	rows, err = tx.Query(ctx, `UPDATE analysis.media_analyses SET owner_content_id = $2 WHERE owner_content_id = $1 RETURNING media_id`, post, rep)
	if err != nil {
		return out, err
	}
	out.media, err = pgx.CollectRows(rows, pgx.RowTo[string])
	return out, err
}
