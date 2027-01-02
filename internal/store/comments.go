package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// Reading the loud comments (owner D-093, item 6). Every comment's latest
// counts are kept (analysis.comment_ranks), or those of each post's best
// (Store.RankKeep, TrimRanks); a comment in none of the groups
// read is held with its text (analysis.comment_holds). A post whose
// comments' counts changed, or that got a held comment, is put on a work
// list (analysis.comment_rank_todo); the ranking job (RankComments) reads
// it and stores the held comments that are now among the post's top ones,
// to be read with reason top.

// rankSQL keeps a comment's latest counts and puts its post on the work
// list when its score or its post changed (or it is new). The old ones are
// read first: the update's RETURNING sees only the new ones. The same
// counts sent again under another post move it (refilePosts). Counts alone
// ($6 false) don't bring a deleted comment back (rankDeleted). With $7 (not
// 0) a comment without a row gets one only when it is among the best $7 of its
// post and has a score of at least $8: any other can't be read as a top one.
const rankSQL = `WITH o AS (SELECT score, post_id FROM analysis.comment_ranks WHERE content_id = $1),
	r AS (
		INSERT INTO analysis.comment_ranks (content_id, post_id, platform, score, counted_at)
		SELECT $1::text, $2::text, $3::text, $4::bigint, $5::timestamptz
		WHERE $7::int = 0 OR EXISTS (SELECT 1 FROM o) OR $4 >= $8::bigint AND $7 > (SELECT count(*) FROM (
			SELECT 1 FROM analysis.comment_ranks b WHERE b.post_id = $2 AND b.score >= $4 AND (b.score > $4 OR b.content_id < $1) LIMIT $7) x)
		ON CONFLICT (content_id) DO UPDATE SET post_id = EXCLUDED.post_id,
			score = CASE WHEN $6 OR analysis.comment_ranks.score >= 0 THEN EXCLUDED.score ELSE analysis.comment_ranks.score END,
			counted_at = EXCLUDED.counted_at, updated_at = now()
		WHERE EXCLUDED.counted_at > analysis.comment_ranks.counted_at
			OR EXCLUDED.counted_at = analysis.comment_ranks.counted_at AND EXCLUDED.post_id <> analysis.comment_ranks.post_id
		RETURNING post_id, score)
	INSERT INTO analysis.comment_rank_todo (post_id)
	SELECT r.post_id FROM r WHERE NOT EXISTS (SELECT 1 FROM o WHERE o.score = r.score AND o.post_id = r.post_id)
	ON CONFLICT (post_id) DO NOTHING`

// queueRank queues a comment's counts; came: with the comment itself.
func (s *Store) queueRank(b *pgx.Batch, c core.CommentCounts, came bool) {
	b.Queue(rankSQL, c.ContentID, c.PostID, c.Platform, c.Score, c.ObservedAt, came, s.RankKeep, s.RankMin)
}

// holdNews says when a held comment that comes again (n, the values sent) is
// news to the one held (o): it is a later observation (version, then observed
// time), but, with $12 (short), not one with nothing new but the time it was
// seen and its score, which comment_ranks keeps. $10: the same one sent again
// under another post moves it (refilePosts).
func holdNews(n, o string) string {
	return strings.NewReplacer("n.", n+".", "o.", o+".").Replace(`((n.version, n.observed_at) > (o.version, o.observed_at)
			AND NOT ($12 AND o.status = 'visible' AND n.created_at = o.created_at AND n.post_id = o.post_id AND n.source_id = o.source_id
				AND n.author_key IS NOT DISTINCT FROM o.author_key AND (o.left_out OR NOT n.left_out)
				AND n.item - 'Score' = o.item - 'Score')
		OR $10 AND n.version = o.version AND n.post_id <> o.post_id)`)
}

// queueHold queues a held comment: the latest observation (version, then
// observed time) wins, and its post goes on the work list, in case its
// counts already place it among the top. The same one sent again under
// another post moves it (refilePosts). leftOut: it is in the sample, and
// held for want of room in the queue. short: its record is kept short
// (shortHold), and one sent again with nothing new but the time it was seen
// and its score (kept in comment_ranks) leaves its row as it is. at: the piece
// of the table it goes to; one held in an earlier piece moves there with its
// news, and stays where it is without any (at.unranked: no post is listed).
func queueHold(b *pgx.Batch, it *core.Item, leftOut, short bool, at holdPlace) error {
	rec, err := json.Marshal(it)
	if short {
		rec, err = shortHold(it)
	}
	if err != nil {
		return fmt.Errorf("hold %s: %w", it.ContentID, err)
	}
	args := []any{it.ContentID, it.CreatedAt, it.Platform, it.ThreadID, it.SourceID, nilIfEmptyBytes(it.AuthorKey), it.Version, it.ObservedAt,
		rec, !it.Misfiled(), leftOut, short}
	const columns = "content_id, created_at, platform, post_id, source_id, author_key, version, observed_at, item, left_out"
	into := `INSERT INTO ` + at.table + ` AS o (` + columns + `) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $11)`
	if !at.piece.IsZero() {
		args = append(args, at.piece)
		into = `INSERT INTO ` + at.table + ` AS o (` + columns + `, piece) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $11, $13)`
	}
	if at.earlier[it.ContentID] {
		const sent = `SELECT $1::text AS content_id, $2::timestamptz AS created_at, $3::text AS platform, $4::text AS post_id, $5::text AS source_id,
			$6::bytea AS author_key, $7::bigint AS version, $8::timestamptz AS observed_at, $9::jsonb AS item, $11::boolean AS left_out`
		b.Queue(`WITH n AS (`+sent+`),
			o AS (DELETE FROM `+holdsTable+` o USING n WHERE o.content_id = $1 AND o.piece < $13 AND `+holdNews("n", "o")+` RETURNING o.*)
			INSERT INTO `+at.table+` (`+columns+`, status, held_at, updated_at, read_at, piece)
			SELECT `+columns+`, status, held_at, updated_at, read_at, $13 FROM o LIMIT 1
			ON CONFLICT (content_id) DO NOTHING`, args...)
		into = `INSERT INTO ` + at.table + ` AS o (` + columns + `, piece) SELECT n.*, $13 FROM (` + sent + `) n
			WHERE NOT EXISTS (SELECT 1 FROM ` + holdsTable + ` h WHERE h.content_id = $1 AND h.piece < $13)`
	}
	rank := `INSERT INTO analysis.comment_rank_todo (post_id) SELECT post_id FROM h ON CONFLICT (post_id) DO NOTHING`
	if at.unranked {
		rank = `SELECT count(*) FROM h`
	}
	b.Queue(`WITH h AS (
			`+into+`
			ON CONFLICT (content_id) DO UPDATE SET created_at = EXCLUDED.created_at, post_id = EXCLUDED.post_id,
				source_id = EXCLUDED.source_id, author_key = EXCLUDED.author_key, version = EXCLUDED.version,
				observed_at = EXCLUDED.observed_at, item = EXCLUDED.item, status = 'visible', updated_at = now(),
				left_out = o.left_out OR EXCLUDED.left_out
			WHERE `+holdNews("EXCLUDED", "o")+`
			RETURNING post_id)
		`+rank, args...)
	return nil
}

// CommentsLeftOut counts, by platform, the comments of the sample held
// unread for want of room in the queue and not read since, with those that
// have left for ClickHouse (DropPiece). Read-only.
func (s *Store) CommentsLeftOut(ctx context.Context) (map[string]int64, error) {
	rows, err := s.DB.Query(ctx, `SELECT platform, sum(n)::bigint FROM (
			SELECT platform, count(*) AS n FROM analysis.comment_holds WHERE left_out AND read_at IS NULL AND status = 'visible' GROUP BY 1
			UNION ALL SELECT l.key, l.value::bigint FROM analysis.comment_hold_pieces, jsonb_each_text(left_out) l) x GROUP BY 1`)
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	var platform string
	var n int64
	_, err = pgx.ForEachRow(rows, []any{&platform, &n}, func() error { out[platform] = n; return nil })
	return out, err
}

// UpsertCommentCounts keeps comments' counts that came without their text
// (a partial comment record, content.metrics.v1), the latest observation
// winning per comment; it returns how many it received. A comment seen
// only through its counts gets a row too, so its post ranks every comment
// (or its best: RankKeep).
func (s *Store) UpsertCommentCounts(ctx context.Context, counts []core.CommentCounts) (int, error) {
	if s.CommentTop <= 0 || len(counts) == 0 {
		return 0, nil
	}
	latest := map[string]core.CommentCounts{}
	var order []string
	for _, c := range counts {
		if c.ContentID == "" || c.PostID == "" || c.ObservedAt.IsZero() {
			continue
		}
		old, ok := latest[c.ContentID]
		if !ok {
			order = append(order, c.ContentID)
		}
		if !ok || c.ObservedAt.After(old.ObservedAt) {
			latest[c.ContentID] = c
		}
	}
	if len(order) == 0 {
		return 0, nil
	}
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		// Counts naming a post filed under an erased account's number.
		posts := make([]string, 0, len(order))
		for _, id := range order {
			posts = append(posts, core.PostAccount(latest[id].PostID))
		}
		sup, err := s.suppressions(ctx, tx, posts)
		if err != nil {
			return err
		}
		b := &pgx.Batch{}
		for _, id := range order {
			c := latest[id]
			if rep, ok := sup[core.PostAccount(c.PostID)]; ok {
				c.PostID = core.ErasedPost(rep)
			}
			s.queueRank(b, c, false)
		}
		return tx.SendBatch(ctx, b).Close()
	})
	if err != nil {
		return 0, err
	}
	return len(order), nil
}

// RankRun counts one ranking pass.
type RankRun struct {
	// Posts ranked; held comments stored to be read (Read, by platform
	// and reason: top, or brand or hot when that now applies too); sample
	// comments still waiting that moved up to top (Raised), and those read
	// already whose results went out again with that reason (Resent);
	// comments among the top that aren't here and weren't read, put on the
	// list to be fetched (Fetch, with Store.HoldsGo); rows below the posts'
	// best that went (Trimmed, with Store.RankKeep); held comments among the
	// top that stay unread for now, by platform (Waits, with Store.OldTopsWait).
	Posts   int
	Read    map[string]map[string]int
	Raised  int
	Resent  int
	Fetch   int
	Trimmed int64
	Waits   map[string]int
}

// RankComments ranks the comments of up to posts posts on the work list:
// each post's top comments by score (at least minScore; ties by content
// ID). A held comment among them is stored and queued to be read with
// reason top (through Ingest, with plan); a sample comment among them
// still waiting in the queue moves up to normal priority and reason top, and
// one read already is published again with that reason (resendAsTop), unless
// it has left since (LeaveComments): it keeps the reason it was read for.
// The posts' work-list rows go once read; if storing fails they are put
// back.
func (s *Store) RankComments(ctx context.Context, top int, minScore int64, posts int, plan Planner) (RankRun, error) {
	run := RankRun{Read: map[string]map[string]int{}}
	if top <= 0 || posts <= 0 {
		return run, nil
	}
	var ids []string
	var held []*core.Item
	var raise, away []string
	postOf := map[string]string{}
	oldWait := s.OldTopsWait != nil && s.OldTopsWait(ctx)
	waits := map[string]int{} // old ones that aren't here and aren't fetched
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		ids, held, raise, away = nil, nil, nil, nil
		clear(postOf)
		clear(waits)
		later := map[string]bool{}
		if err := holdsByIndex(ctx, tx); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `WITH t AS (
				SELECT post_id FROM analysis.comment_rank_todo ORDER BY since LIMIT $1 FOR UPDATE SKIP LOCKED)
			DELETE FROM analysis.comment_rank_todo d USING t WHERE d.post_id = t.post_id RETURNING d.post_id`, posts)
		if err != nil {
			return err
		}
		ids, err = pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || len(ids) == 0 {
			return err
		}
		rows, err = tx.Query(ctx, `SELECT p.post_id, r.content_id, `+heldItem+`, i.content_id IS NOT NULL, h.content_id IS NOT NULL, r.is_old, r.platform
			FROM unnest($1::text[]) AS p(post_id)
			CROSS JOIN LATERAL (
				-- A deleted comment, held or stored, takes no place.
				SELECT x.content_id, x.was_read, x.is_old, x.platform FROM analysis.comment_ranks x
				WHERE x.post_id = p.post_id AND x.score >= $3
				  AND NOT EXISTS (SELECT 1 FROM analysis.comment_holds d WHERE d.content_id = x.content_id AND d.status = 'deleted')
				  AND NOT EXISTS (SELECT 1 FROM analysis.content_index d WHERE d.content_id = x.content_id AND NOT d.visible)
				ORDER BY x.score DESC, x.content_id LIMIT $2) r
			LEFT JOIN analysis.content_index i ON i.content_id = r.content_id
			LEFT JOIN analysis.comment_holds h ON h.content_id = r.content_id AND h.status = 'visible'
			WHERE $4 AND NOT r.was_read OR i.content_id IS NOT NULL OR h.content_id IS NOT NULL`, ids, top, minScore, s.HoldsGo)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var post, id, platform string
			var rec []byte
			var stored, here, old bool
			if err := rows.Scan(&post, &id, &rec, &stored, &here, &old, &platform); err != nil {
				return err
			}
			if stored {
				raise = append(raise, id)
				continue
			}
			if !here && old && oldWait {
				later[post] = true
				waits[platform]++
				continue
			}
			if !here {
				away = append(away, id)
				continue
			}
			it, err := readHold(rec)
			if err != nil {
				return fmt.Errorf("held comment %s: %w", id, err)
			}
			it.ReadAs = core.ReadTop
			held = append(held, it)
			postOf[it.ContentID] = post
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
		if len(later) > 0 {
			if _, err := tx.Exec(ctx, `INSERT INTO analysis.comment_rank_later (post_id) SELECT unnest($1::text[]) ON CONFLICT (post_id) DO NOTHING`,
				slices.Sorted(maps.Keys(later))); err != nil {
				return err
			}
		}
		if s.ReadGoes {
			if away, err = notRead(ctx, tx, away); err != nil {
				return err
			}
		}
		if len(away) > 0 {
			tag, err := tx.Exec(ctx, `INSERT INTO analysis.comment_fetches (content_id) SELECT unnest($1::text[]) ON CONFLICT DO NOTHING`, away)
			if err != nil {
				return err
			}
			run.Fetch = int(tag.RowsAffected())
		}
		if len(raise) > 0 {
			// Sample comments still waiting: read as top, ahead of the
			// sample (an old one stays history, behind everything).
			// One whose result is being written now is left to resendAsTop.
			tag, err := tx.Exec(ctx, `WITH i AS (
					SELECT content_id, created_at FROM analysis.content_index
					WHERE content_id = ANY($1) AND state = 'queued' FOR UPDATE SKIP LOCKED),
				c AS (
					UPDATE analysis.content_items c SET read_reason = 'top' FROM i
					WHERE c.created_at = i.created_at AND c.content_id = i.content_id AND c.read_reason = 'sample'
					RETURNING c.content_id)
				UPDATE analysis.analysis_queue q SET priority = $2 FROM c
				WHERE q.content_id = c.content_id AND q.priority = $3`, raise, core.PriorityNormal, core.PriorityBackground)
			if err != nil {
				return err
			}
			run.Raised = int(tag.RowsAffected())
			n, err := s.topsForward(ctx, tx, raise)
			if err != nil {
				return err
			}
			run.Raised += n
		}
		return nil
	})
	if err != nil || len(ids) == 0 {
		return run, err
	}
	run.Posts = len(ids)
	trimmed, terr := s.trimPosts(ctx, ids, time.Time{})
	if run.Trimmed = trimmed; terr != nil {
		// The next pass over all posts does it (TrimRanks).
		slog.Warn("analysis: these posts' ranking isn't trimmed yet", "err", terr)
	}
	// again puts the posts back on the work list: ranked on the next pass.
	again := func(err error) error {
		if _, perr := s.DB.Exec(ctx, `INSERT INTO analysis.comment_rank_todo (post_id) SELECT unnest($1::text[])
			ON CONFLICT (post_id) DO NOTHING`, ids); perr != nil {
			err = errors.Join(err, fmt.Errorf("work list not restored: %w", perr))
		}
		return err
	}
	if held, run.Waits, err = s.setTopsAside(ctx, held, func(it *core.Item) string { return postOf[it.ContentID] }, plan); err != nil {
		return run, again(err)
	}
	if run.Waits == nil {
		run.Waits = waits
	} else {
		for platform, n := range waits {
			run.Waits[platform] += n
		}
	}
	for _, group := range groupByPlatform(held) {
		st, err := s.Ingest(ctx, group, plan)
		if err != nil {
			return run, again(err)
		}
		run.Read[group[0].Platform] = st.Reads
	}
	for part := range slices.Chunk(raise, resendAtOnce) {
		n, err := s.resendAsTop(ctx, part)
		run.Resent += n
		if err != nil {
			return run, again(err)
		}
	}
	return run, nil
}

// setTopsAside splits off the old ones (history) of these top comments while
// the queue has no room for them (OldTopsWait): they stay as they are, unread,
// and their posts go on a list of their own (analysis.comment_rank_later)
// until RankLater brings them back. One read for another reason too, a brand
// or a hot account, doesn't wait. rest are the others, and waits counts those
// that wait, by platform.
func (s *Store) setTopsAside(ctx context.Context, items []*core.Item, post func(*core.Item) string, plan Planner) (rest []*core.Item, waits map[string]int, err error) {
	if s.OldTopsWait == nil || len(items) == 0 || !s.OldTopsWait(ctx) {
		return items, nil, nil
	}
	waits = map[string]int{}
	var ids, posts []string
	for _, it := range items {
		if pl := plan(it); pl.Priority != core.PriorityHistory || pl.Read != "" || s.OldTopStays != nil && s.OldTopStays(it) {
			rest = append(rest, it)
			continue
		}
		waits[it.Platform]++
		ids, posts = append(ids, it.ContentID), append(posts, post(it))
	}
	if len(posts) == 0 {
		return rest, waits, nil
	}
	slices.Sort(posts)
	b := &pgx.Batch{}
	queueTopsLater(b, ids, slices.Compact(posts))
	if err := s.DB.SendBatch(ctx, b).Close(); err != nil {
		return nil, nil, fmt.Errorf("posts whose top comments wait: %w", err)
	}
	return rest, waits, nil
}

// PostsLater counts the posts whose top comments wait for room.
func (s *Store) PostsLater(ctx context.Context) (int64, error) {
	var n int64
	err := s.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.comment_rank_later`).Scan(&n)
	return n, err
}

// RankLater puts up to n of the posts whose top comments wait for room back
// on the ranking job's list, the longest there first.
func (s *Store) RankLater(ctx context.Context, n int) (int64, error) {
	tag, err := s.DB.Exec(ctx, `WITH l AS (
			SELECT post_id FROM analysis.comment_rank_later ORDER BY since LIMIT $1 FOR UPDATE SKIP LOCKED),
		d AS (DELETE FROM analysis.comment_rank_later r USING l WHERE r.post_id = l.post_id RETURNING r.post_id)
		INSERT INTO analysis.comment_rank_todo (post_id) SELECT post_id FROM d
		-- One that is on it already is ranked anyway; written, so it counts.
		ON CONFLICT (post_id) DO UPDATE SET since = comment_rank_todo.since`, n)
	if err != nil {
		return 0, fmt.Errorf("posts whose top comments wait: %w", err)
	}
	return tag.RowsAffected(), nil
}

// resendAtOnce is how many top comments resendAsTop looks at in one
// transaction, which keeps those it sends again locked meanwhile.
const resendAtOnce = 500

// resendAsTop gives the comments of the sample among ids, all now among
// their post's top ones, the reason top although they have been read, and
// publishes their results once more with it, under a higher version and
// without an AI call (contracts v1.19.1): whoever scales the sample to all
// comments would otherwise count one of the most liked for ten. The post of
// a comment whose result is being written meanwhile is ranked again.
func (s *Store) resendAsTop(ctx context.Context, ids []string) (int, error) {
	n := 0
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var err error
		if n, err = s.resendAs(ctx, tx, ids, core.ReadTop); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO analysis.comment_rank_todo (post_id)
			SELECT DISTINCT r.post_id FROM analysis.content_index i
			JOIN analysis.content_items c ON c.created_at = i.created_at AND c.content_id = i.content_id AND c.read_reason = 'sample'
			JOIN analysis.comment_ranks r ON r.content_id = i.content_id
			WHERE i.content_id = ANY($1) AND i.state IN ('queued', 'analyzed') ON CONFLICT (post_id) DO NOTHING`, ids)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("sample comments now among the top, sent again: %w", err)
	}
	return n, nil
}

// resendAs gives the comments of the sample among ids that have been read another
// reason, publishes their results once more with it and says how many. One whose
// row somebody else holds now is left out.
func (s *Store) resendAs(ctx context.Context, tx pgx.Tx, ids []string, reason string) (int, error) {
	rows, err := tx.Query(ctx, `WITH i AS (
			SELECT i.content_id, i.created_at FROM analysis.content_index i
			JOIN analysis.content_items c ON c.created_at = i.created_at AND c.content_id = i.content_id
			WHERE i.content_id = ANY($1) AND i.state = 'analyzed' AND c.read_reason = 'sample'
			FOR UPDATE OF i SKIP LOCKED)
		UPDATE analysis.content_items c SET read_reason = $2 FROM i
		WHERE c.created_at = i.created_at AND c.content_id = i.content_id AND c.read_reason = 'sample'
		RETURNING c.created_at, c.content_id`, ids, reason)
	if err != nil {
		return 0, err
	}
	keys, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (k itemKey, err error) {
		return k, row.Scan(&k.createdAt, &k.contentID)
	})
	if err != nil {
		return 0, err
	}
	_, err = s.republishItems(ctx, tx, keys)
	return len(keys), err
}

// groupByPlatform splits items by platform, in first-seen order.
func groupByPlatform(items []*core.Item) [][]*core.Item {
	var order []string
	groups := map[string][]*core.Item{}
	for _, it := range items {
		if _, ok := groups[it.Platform]; !ok {
			order = append(order, it.Platform)
		}
		groups[it.Platform] = append(groups[it.Platform], it)
	}
	out := make([][]*core.Item, 0, len(order))
	for _, p := range order {
		out = append(out, groups[p])
	}
	return out
}
