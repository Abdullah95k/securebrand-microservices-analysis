package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// The ranking keeps each post's best (analysis.comments.ranks): only the most
// liked of a post are ever read as its top ones, so the counts of the others
// serve nothing. They come again with the comment's next observation, and
// ClickHouse has every one. A deleted comment's mark (rankDeleted) stays. A
// post none of whose comments was counted for a while leaves whole; its
// comments rank anew once it is seen again.

// rankTrimAtOnce is how many rows go in one transaction (a test lowers it).
var rankTrimAtOnce = 10_000

// trimPosts takes the comments of these posts that aren't among its RankKeep
// best out of the ranking and, with a time, every comment of a post none of
// whose comments was counted since. A comment whose counts are being written
// right now is left out: its post is ranked again if they changed.
func (s *Store) trimPosts(ctx context.Context, posts []string, since time.Time) (int64, error) {
	if s.RankKeep <= 0 || len(posts) == 0 {
		return 0, nil
	}
	var all int64
	for {
		tag, err := s.DB.Exec(ctx, `DELETE FROM analysis.comment_ranks d WHERE d.content_id = ANY(ARRAY(
				SELECT r.content_id FROM unnest($1::text[]) AS p(post_id)
				LEFT JOIN LATERAL (
					SELECT b.score, b.content_id FROM analysis.comment_ranks b WHERE b.post_id = p.post_id AND b.score >= greatest($3::bigint, 0)
					ORDER BY b.score DESC, b.content_id OFFSET $2::int - 1 LIMIT 1) l ON true
				CROSS JOIN LATERAL (SELECT $4::timestamptz IS NOT NULL AND NOT EXISTS (
					SELECT 1 FROM analysis.comment_ranks b WHERE b.post_id = p.post_id AND b.score >= 0 AND b.updated_at >= $4) AS old) o
				JOIN analysis.comment_ranks r ON r.post_id = p.post_id AND r.score >= 0
					AND (o.old OR r.score < $3 OR r.score < l.score OR r.score = l.score AND r.content_id > l.content_id)
				LIMIT $5 FOR UPDATE OF r SKIP LOCKED))`,
			posts, s.RankKeep, s.RankMin, nilIfZero(since), rankTrimAtOnce)
		if err != nil {
			return all, fmt.Errorf("ranked comments: %w", err)
		}
		all += tag.RowsAffected()
		if tag.RowsAffected() < int64(rankTrimAtOnce) {
			return all, nil
		}
	}
}

// TrimRanks trims up to n posts, the next ones by ID after a post, and gives
// the last of them ("": there are no more). A post none of whose comments was
// counted since leaves the ranking.
func (s *Store) TrimRanks(ctx context.Context, after string, n int, since time.Time) (last string, gone int64, err error) {
	// From post to post in the index, not over every comment of each.
	rows, err := s.DB.Query(ctx, `WITH RECURSIVE p AS (
			(SELECT post_id, 1 AS n FROM analysis.comment_ranks WHERE post_id > $1 ORDER BY post_id LIMIT 1)
			UNION ALL
			SELECT (SELECT r.post_id FROM analysis.comment_ranks r WHERE r.post_id > p.post_id ORDER BY r.post_id LIMIT 1), p.n + 1
			FROM p WHERE p.post_id IS NOT NULL AND p.n < $2)
		SELECT post_id FROM p WHERE post_id IS NOT NULL ORDER BY n`, after, n)
	if err != nil {
		return "", 0, fmt.Errorf("ranked posts: %w", err)
	}
	posts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return "", 0, fmt.Errorf("ranked posts: %w", err)
	}
	if gone, err = s.trimPosts(ctx, posts, since); err != nil || len(posts) < n {
		return "", gone, err
	}
	return posts[len(posts)-1], gone, nil
}

// notRead takes those out of ids, none of them here, that were read and have
// left (rememberLeft), and marks them as read in the ranking, which doesn't
// know it when they had no place there as they left.
func notRead(ctx context.Context, tx pgx.Tx, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	keys := make([]int64, len(ids))
	for i, id := range ids {
		keys[i] = commentKey(id)
	}
	rows, err := tx.Query(ctx, `WITH u AS MATERIALIZED (
			SELECT u.id, EXISTS (SELECT 1 FROM analysis.audience_comments e WHERE e.comment_key = u.key AND e.read_text IS NOT NULL)
				OR EXISTS (SELECT 1 FROM analysis.comments_left l WHERE l.comment_key = u.key) AS was_read
			FROM unnest($1::text[], $2::bigint[]) AS u(id, key)),
		marked AS (UPDATE analysis.comment_ranks r SET was_read = true FROM u WHERE u.was_read AND r.content_id = u.id)
		SELECT id FROM u WHERE NOT was_read`, ids, keys)
	if err != nil {
		return nil, fmt.Errorf("comments that have left: %w", err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("comments that have left: %w", err)
	}
	return out, nil
}
