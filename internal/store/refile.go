package store

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// Until 22 December 2026 fbs filed some Facebook posts under their page's
// own number (core.AccountPost; 2 of 122,432 in November). When it reads
// such a post again it sends it under its real ID, with its comments, and
// withdraws the old ID with a tombstone. Here the stored post takes its
// real ID when that record arrives: the same page's post, of the same
// moment, with the same text or a media file in common (a page can publish
// two posts in one second: then each stays as it is). Its analysis, its
// comments and its files come with it, so it isn't counted twice, nor
// analysed again unless its text changed, and nothing is deleted. The
// tombstone itself changes nothing here: it can arrive before the post does,
// and doesn't say which post it was.

// postRow is what a stored post is recognised by.
type postRow struct {
	id    string
	at    time.Time
	text  string
	media []string
}

func scanPost(r pgx.CollectableRow) (postRow, error) {
	var p postRow
	err := r.Scan(&p.id, &p.at, &p.text, &p.media)
	return p, err
}

// is reports whether the stored post and the item, of one page, are the
// same post under two IDs.
func (p postRow) is(it *core.Item) bool {
	return p.at.Equal(it.CreatedAt) && (p.text != "" && p.text == it.Text ||
		slices.ContainsFunc(p.media, func(m string) bool { return slices.Contains(it.MediaIDs, m) }))
}

// refilePosts gives the stored posts that items hold the real ID of that
// ID, and an item that still names a post by its page's number the real ID
// already stored (or in items). It returns the items to store, and how many
// stored posts were renamed.
func (s *Store) refilePosts(ctx context.Context, tx pgx.Tx, items []*core.Item) ([]*core.Item, int, error) {
	var filed []string
	for _, it := range items {
		if it.Kind == core.KindPost {
			if id := core.AccountPost(it.SourceID); id != "" {
				filed = append(filed, id)
			}
		}
	}
	if len(filed) == 0 {
		return items, 0, nil
	}
	rows, err := tx.Query(ctx, `SELECT i.content_id, i.created_at, coalesce(c.text, ''), coalesce(c.media_ids, '{}')
		FROM analysis.content_index i
		JOIN analysis.content_items c ON c.created_at = i.created_at AND c.content_id = i.content_id
		WHERE i.content_id = ANY($1) FOR UPDATE OF i`, filed)
	if err != nil {
		return nil, 0, err
	}
	posts, err := pgx.CollectRows(rows, scanPost)
	if err != nil {
		return nil, 0, err
	}
	held := map[string]postRow{}
	for _, p := range posts {
		held[p.id] = p
	}
	renamed := 0
	for _, it := range items {
		old := core.AccountPost(it.SourceID)
		p, ok := held[old]
		if !ok || it.Kind != core.KindPost || it.Misfiled() || !p.is(it) {
			continue
		}
		var stored bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.content_index WHERE content_id = $1)`, it.ContentID).Scan(&stored); err != nil {
			return nil, 0, err
		}
		if stored {
			continue // two workers stored both at once: each stays as it is
		}
		if err := s.renamePost(ctx, tx, old, it.ContentID, p.at); err != nil {
			return nil, 0, err
		}
		delete(held, old)
		renamed++
	}
	// An older record of such a post, after the real one: the same post.
	again := false
	for _, it := range items {
		if it.Kind != core.KindPost || !it.Misfiled() {
			continue
		}
		if p, ok := held[it.ContentID]; ok && p.is(it) {
			continue
		}
		id, err := realPost(ctx, tx, it, items)
		if err != nil {
			return nil, 0, err
		}
		if id != "" {
			it.ReplacePost(it.ContentID, id)
			it.ContentID, again = id, true
		}
	}
	if again {
		items = latest(items)
	}
	return items, renamed, nil
}

// realPost is the item's post under its real ID, stored or among items; ""
// when there is none, or more than one.
func realPost(ctx context.Context, tx pgx.Tx, it *core.Item, items []*core.Item) (string, error) {
	rows, err := tx.Query(ctx, `SELECT content_id, created_at, coalesce(text, ''), coalesce(media_ids, '{}') FROM analysis.content_items
		WHERE created_at = $1 AND source_id = $2 AND kind = $3 AND content_id <> $4`, it.CreatedAt, it.SourceID, core.KindPost, it.ContentID)
	if err != nil {
		return "", err
	}
	posts, err := pgx.CollectRows(rows, scanPost)
	if err != nil {
		return "", err
	}
	for _, o := range items {
		if o.Kind == core.KindPost && o.SourceID == it.SourceID && o.ContentID != it.ContentID {
			posts = append(posts, postRow{id: o.ContentID, at: o.CreatedAt, text: o.Text, media: o.MediaIDs})
		}
	}
	found := map[string]bool{}
	for _, p := range posts {
		if p.is(it) {
			found[p.id] = true
		}
	}
	if len(found) == 1 {
		for id := range found {
			return id, nil
		}
	}
	return "", nil
}

// renamePost gives the post old, created at at, the ID to, with everything
// stored under it, and publishes its analysis, its comments' and its files'
// again.
func (s *Store) renamePost(ctx context.Context, tx pgx.Tx, old, to string, at time.Time) error {
	for _, q := range []string{
		`UPDATE analysis.content_items SET content_id = $3, thread_id = CASE WHEN thread_id = $2 THEN $3 ELSE thread_id END
			WHERE created_at = $1 AND content_id = $2`,
		`UPDATE analysis.analyses SET content_id = $3 WHERE created_at = $1 AND content_id = $2`,
	} {
		if _, err := tx.Exec(ctx, q, at, old, to); err != nil {
			return fmt.Errorf("refile post: %w", err)
		}
	}
	names := []string{"content_index", "entity_mentions", "analysis_queue", "dead_letters", "embed_queue"}
	var hasEmbeddings bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('analysis.embeddings') IS NOT NULL`).Scan(&hasEmbeddings); err != nil {
		return err
	}
	if hasEmbeddings {
		names = append(names, "embeddings")
	}
	for _, table := range names {
		if _, err := tx.Exec(ctx, `UPDATE analysis.`+table+` SET content_id = $2 WHERE content_id = $1`, old, to); err != nil {
			return fmt.Errorf("refile post: %s: %w", table, err)
		}
	}
	for _, q := range []string{
		// A batch in flight finds its item by its place in the list.
		`UPDATE analysis.provider_requests SET content_ids = array_replace(content_ids, $1, $2) WHERE $1 = ANY(content_ids)`,
		`UPDATE analysis.entity_candidates SET examples = array_replace(examples, $1, $2) WHERE $1 = ANY(examples)`,
	} {
		if _, err := tx.Exec(ctx, q, old, to); err != nil {
			return fmt.Errorf("refile post: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM analysis.outbox WHERE topic = $1 AND key = $2`, topics.AnalysisResult, old); err != nil {
		return fmt.Errorf("refile post: %w", err)
	}
	moved, err := movePost(ctx, tx, old, to)
	if err != nil {
		return fmt.Errorf("refile post: %w", err)
	}
	if _, err := s.republishItems(ctx, tx, append(moved.comments, itemKey{createdAt: at, contentID: to})); err != nil {
		return err
	}
	_, err = s.republishMedia(ctx, tx, moved.media, nil)
	return err
}

// movedPost is what movePost moved: the comments and the analysed files, to
// publish again, and how many held comments and files.
type movedPost struct {
	comments    []itemKey
	media       []string
	held, files int64
}

// movePost puts everything on the post old on the post to: its comments,
// held ones too, their ranking, and its files.
func movePost(ctx context.Context, tx pgx.Tx, old, to string) (movedPost, error) {
	var out movedPost
	rows, err := tx.Query(ctx, `UPDATE analysis.content_items SET thread_id = $2,
			parent_id = CASE WHEN parent_id = $1 THEN $2 ELSE parent_id END
		WHERE thread_id = $1 RETURNING created_at, content_id`, old, to)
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
	exec := func(n *int64, q string) error {
		tag, err := tx.Exec(ctx, q, old, to)
		if n != nil {
			*n = tag.RowsAffected()
		}
		return err
	}
	for _, q := range []struct {
		n   *int64
		sql string
	}{
		{nil, `UPDATE analysis.analysis_queue SET thread_id = $2 WHERE thread_id = $1`},
		{nil, `WITH d AS (DELETE FROM analysis.media_waits WHERE content_id = $1 RETURNING created_at, platform, kind, files, since, until, little, media_ids, client, rest_until)
			INSERT INTO analysis.media_waits (content_id, created_at, platform, kind, files, since, until, little, media_ids, client, rest_until)
			SELECT $2, created_at, platform, kind, files, since, until, little, media_ids, client, rest_until FROM d ON CONFLICT (content_id) DO NOTHING`},
		{&out.held, `UPDATE analysis.comment_holds SET post_id = $2, updated_at = now(), item = item || jsonb_build_object('ThreadID', $2::text,
				'ParentID', CASE WHEN item->>'ParentID' = $1 THEN $2 ELSE coalesce(item->>'ParentID', $2) END)
			WHERE post_id = $1`},
		{nil, `UPDATE analysis.full_read_waiting SET post_id = $2 WHERE post_id = $1`},
		{nil, `WITH d AS (DELETE FROM analysis.full_read_set WHERE key = $1 RETURNING kind, source_id, added_at)
			INSERT INTO analysis.full_read_set (key, kind, source_id, added_at) SELECT $2, kind, source_id, added_at FROM d ON CONFLICT (key) DO NOTHING`},
		{nil, `WITH d AS (DELETE FROM analysis.full_read_from WHERE key = $1 RETURNING since, search_id, searched_at)
			INSERT INTO analysis.full_read_from AS f (key, since, search_id, searched_at) SELECT $2, since, search_id, searched_at FROM d
			ON CONFLICT (key) DO UPDATE SET since = greatest(f.since, EXCLUDED.since)`},
		{nil, `WITH d AS (DELETE FROM analysis.full_read_gaps WHERE post_id = $1 RETURNING until)
			INSERT INTO analysis.full_read_gaps AS g (post_id, until) SELECT $2, until FROM d
			ON CONFLICT (post_id) DO UPDATE SET until = greatest(g.until, EXCLUDED.until)`},
		{nil, `UPDATE analysis.comment_ranks SET post_id = $2 WHERE post_id = $1`},
		{nil, `WITH d AS (DELETE FROM analysis.comment_rank_todo WHERE post_id = $1 RETURNING since)
			INSERT INTO analysis.comment_rank_todo (post_id, since) SELECT $2, since FROM d ON CONFLICT (post_id) DO NOTHING`},
		{nil, `WITH d AS (DELETE FROM analysis.comment_rank_later WHERE post_id = $1 RETURNING since)
			INSERT INTO analysis.comment_rank_later (post_id, since) SELECT $2, since FROM d ON CONFLICT (post_id) DO NOTHING`},
		{&out.files, `UPDATE analysis.media_jobs SET owner_content_id = $2 WHERE owner_content_id = $1`},
		{nil, `UPDATE analysis.face_media SET owner_content_id = $2 WHERE owner_content_id = $1`},
	} {
		if err := exec(q.n, q.sql); err != nil {
			return out, err
		}
	}
	rows, err = tx.Query(ctx, `UPDATE analysis.media_analyses SET owner_content_id = $2 WHERE owner_content_id = $1 RETURNING media_id`, old, to)
	if err != nil {
		return out, err
	}
	out.media, err = pgx.CollectRows(rows, pgx.RowTo[string])
	return out, err
}
