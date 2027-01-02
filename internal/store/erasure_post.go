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
// held ones too, and so do its files.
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
			`DELETE FROM analysis.media_waits WHERE content_id = $1`,
			`DELETE FROM analysis.dead_letters WHERE content_id = $1`,
			`DELETE FROM analysis.embed_queue WHERE content_id = $1`,
			`DELETE FROM analysis.past_readings WHERE content_id = $1`,
			`DELETE FROM analysis.model_trial_texts WHERE content_id = $1`, // its readings go along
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

	moved, err := movePost(ctx, tx, post, rep)
	if err != nil {
		return out, fmt.Errorf("erase account post: %w", err)
	}
	out.comments, out.media = moved.comments, moved.media
	stats["account_post_comments"] += int64(len(moved.comments))
	stats["account_post_held"] += moved.held
	stats["account_post_media"] += moved.files
	return out, nil
}
