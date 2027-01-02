package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// What happens to a piece of the held comments whose time is over
// (analysis.comments.pieces): its comments are looked up in the platform's
// ClickHouse (PieceComments), those it doesn't have move to the newest piece
// (MoveHeld), and the piece goes as a whole (DropPiece). The list from before
// the pieces (HoldsFirst) goes the same way, but last and only when asked for
// (FirstPiece). Nothing is written to an older piece but what became of a
// comment, so what was looked up is what goes.

// rankDeleted is the score of a deleted comment whose text isn't here: no
// ranking takes it, and it isn't fetched. Only the comment itself coming again
// changes it.
const rankDeleted = -1

// ErrPieceChanged: a piece on its way out held more comments than ClickHouse
// was found to have of it. It is put back.
var ErrPieceChanged = errors.New("held comments: a piece holds more comments than ClickHouse was found to have")

// PieceCheck counts a piece's comments by what ClickHouse has of them.
type PieceCheck struct{ Comments, Same, Newer, Other, Missing, Moved int64 }

// HeldText is a held comment as its lookup needs it.
type HeldText struct {
	ID, Text   string
	Version    int64
	ObservedAt time.Time
}

// AloneOnHolds runs fn while no other replica does; false: one does.
func (s *Store) AloneOnHolds(ctx context.Context, fn func() error) (ran bool, err error) {
	return s.alone(ctx, "analysis.held_pieces", fn)
}

// EndedPiece is a piece whose time is over.
type EndedPiece struct {
	Start time.Time
	// Checked is when it was last looked up (zero: never).
	Checked time.Time
	// Found is what that lookup found (FirstPiece only).
	Found PieceCheck
}

// End is when the piece's time was over.
func (p EndedPiece) End() time.Time { return p.Start.Add(holdPiece) }

// EndedPieces gives the pieces that ended before a time, the oldest first;
// with counted, only those whose day the keyword discovery has counted, as it
// reads the comments held that day.
func (s *Store) EndedPieces(ctx context.Context, before time.Time, counted bool) ([]EndedPiece, error) {
	rows, err := s.DB.Query(ctx, `SELECT c.relname, k.checked_at FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
		LEFT JOIN analysis.comment_hold_pieces k ON c.relname = 'comment_holds_p' || to_char(k.piece AT TIME ZONE 'UTC', 'YYYYMMDDHH24')
		WHERE i.inhparent = '`+holdsTable+`'::regclass AND c.relname LIKE 'comment\_holds\_p%' ORDER BY c.relname`)
	if err != nil {
		return nil, fmt.Errorf("held comments: %w", err)
	}
	var out []EndedPiece
	var name string
	var checked *time.Time
	if _, err := pgx.ForEachRow(rows, []any{&name, &checked}, func() error {
		start, err := time.Parse("2006010215", strings.TrimPrefix(name, "comment_holds_p"))
		if err != nil {
			return fmt.Errorf("piece %s: %w", name, err)
		}
		p := EndedPiece{Start: start}
		if checked != nil {
			p.Checked = *checked
		}
		if !p.End().After(before) {
			out = append(out, p)
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("held comments: %w", err)
	}
	if !counted || len(out) == 0 {
		return out, nil
	}
	days, err := s.DiscoveryCounted(ctx, out[0].Start.In(s.Loc), out[len(out)-1].Start.In(s.Loc))
	if err != nil {
		return nil, fmt.Errorf("held comments: %w", err)
	}
	kept := out[:0]
	for _, p := range out {
		if days[Date(p.Start.In(s.Loc))] {
			kept = append(kept, p)
		}
	}
	return kept, nil
}

// FirstPiece gives the list from before the pieces, nil when it isn't there (the
// table isn't in pieces, or it has gone). ready: a piece after it has gone. Then
// the days it holds comments of are counted, as that piece waited for its own,
// and going by the lookup has worked.
func (s *Store) FirstPiece(ctx context.Context) (p *EndedPiece, ready bool, err error) {
	var checked *time.Time
	var n PieceCheck
	err = s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.comment_hold_pieces WHERE piece > $1 AND dropped_at IS NOT NULL),
			k.checked_at, coalesce(k.comments, 0), coalesce(k.same, 0), coalesce(k.newer, 0), coalesce(k.other, 0), coalesce(k.missing, 0), coalesce(k.moved, 0)
		FROM pg_inherits LEFT JOIN analysis.comment_hold_pieces k ON k.piece = $1
		WHERE inhparent = '`+holdsTable+`'::regclass AND inhrelid = to_regclass('analysis.`+holdsFirst+`')`, HoldsFirst).
		Scan(&ready, &checked, &n.Comments, &n.Same, &n.Newer, &n.Other, &n.Missing, &n.Moved)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("held comments: %w", err)
	}
	p = &EndedPiece{Start: HoldsFirst, Found: n}
	if checked != nil {
		p.Checked = *checked
	}
	return p, ready, nil
}

// PieceComments gives up to n comments of a piece, by ID, from after an ID on.
func (s *Store) PieceComments(ctx context.Context, piece time.Time, after string, n int) ([]HeldText, error) {
	rows, err := s.DB.Query(ctx, `SELECT content_id, coalesce(item->>'Text', ''), version, observed_at FROM analysis.`+holdPieceName(piece)+`
		WHERE content_id > $1 ORDER BY content_id LIMIT $2`, after, n)
	if err != nil {
		return nil, fmt.Errorf("held comments: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (h HeldText, err error) {
		return h, r.Scan(&h.ID, &h.Text, &h.Version, &h.ObservedAt)
	})
	if err != nil {
		return nil, fmt.Errorf("held comments: %w", err)
	}
	return out, nil
}

// MoveHeld moves comments of a piece to the piece of now, so that they stay,
// and says how many it moved.
func (s *Store) MoveHeld(ctx context.Context, piece time.Time, ids []string, now time.Time) (moved int64, err error) {
	if len(ids) == 0 {
		return 0, nil
	}
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		moved, err = moveHeld(ctx, tx, piece, ids, now)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("held comments: %w", err)
	}
	return moved, nil
}

func moveHeld(ctx context.Context, tx pgx.Tx, piece time.Time, ids []string, now time.Time) (int64, error) {
	at, err := holdsPlace(ctx, tx, now, nil)
	if err != nil {
		return 0, err
	}
	if !at.piece.After(piece) {
		return 0, fmt.Errorf("piece %s isn't over", holdPieceName(piece))
	}
	const columns = "content_id, created_at, platform, post_id, source_id, author_key, version, observed_at, item, left_out, status, held_at, updated_at, read_at"
	tag, err := tx.Exec(ctx, `WITH o AS (DELETE FROM analysis.`+holdPieceName(piece)+` WHERE content_id = ANY($1) RETURNING *)
		INSERT INTO `+at.table+` (`+columns+`, piece) SELECT `+columns+`, $2 FROM o ON CONFLICT (content_id) DO NOTHING`, ids, at.piece)
	return tag.RowsAffected(), err
}

// keepAtOnce is how many waiting comments are looked for in a piece at once.
const keepAtOnce = 5000

// waitForTurn gives the comments that wait for their turn to be read: those over
// the day's limit of the followed names (tracked_name_waiting) and those of the
// set read in full, which wait for its money (full_read_waiting).
func waitForTurn(ctx context.Context, tx pgx.Tx) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT content_id FROM analysis.tracked_name_waiting UNION SELECT content_id FROM analysis.full_read_waiting ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// keepWaiting moves those of these waiting comments that are in the piece to the
// piece of now: who reads them takes their text from here.
func keepWaiting(ctx context.Context, tx pgx.Tx, piece, now time.Time, ids []string) error {
	if err := holdsByIndex(ctx, tx); err != nil {
		return err
	}
	kept := int64(0)
	for some := range slices.Chunk(ids, keepAtOnce) {
		rows, err := tx.Query(ctx, `SELECT content_id FROM analysis.`+holdPieceName(piece)+`
			WHERE content_id = ANY($1) AND read_at IS NULL AND status = 'visible'`, some)
		if err != nil {
			return err
		}
		here, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		if len(here) == 0 {
			continue
		}
		n, err := moveHeld(ctx, tx, piece, here, now)
		if err != nil {
			return err
		}
		kept += n
	}
	if kept == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE analysis.comment_hold_pieces SET moved = moved + $2 WHERE piece = $1`, piece, kept)
	return err
}

// PieceChecked keeps what a piece's lookup found.
func (s *Store) PieceChecked(ctx context.Context, piece time.Time, c PieceCheck) error {
	_, err := s.DB.Exec(ctx, `INSERT INTO analysis.comment_hold_pieces (piece, checked_at, comments, same, newer, other, missing, moved)
		VALUES ($1, now(), $2, $3, $4, $5, $6, $7) ON CONFLICT (piece) DO UPDATE SET checked_at = now(), comments = EXCLUDED.comments,
			same = EXCLUDED.same, newer = EXCLUDED.newer, other = EXCLUDED.other, missing = EXCLUDED.missing, moved = EXCLUDED.moved`,
		piece, c.Comments, c.Same, c.Newer, c.Other, c.Missing, c.Moved)
	if err != nil {
		return fmt.Errorf("held comments: %w", err)
	}
	return nil
}

// DropPiece drops a piece whose comments, those that were moved aside, are
// all in ClickHouse (PieceChecked), and says how many went with it. Those that
// wait to be read move to the piece of now (keepWaiting). Then it is taken out
// of the table, for which it waits at most 3 seconds (busy: it didn't get its
// turn and stays); then, with nobody waiting, what has to stay is written where
// it belongs and the piece is dropped.
func (s *Store) DropPiece(ctx context.Context, piece, now time.Time) (dropped int64, busy bool, err error) {
	var kept []string
	if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) (err error) {
		if kept, err = waitForTurn(ctx, tx); err != nil {
			return err
		}
		return keepWaiting(ctx, tx, piece, now, kept)
	}); err != nil {
		return 0, false, fmt.Errorf("held comments: piece %s: %w", holdPieceName(piece), err)
	}
	slices.Sort(kept)
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, holdsLockTimeout+`; LOCK TABLE ONLY `+holdsTable+` IN ACCESS EXCLUSIVE MODE`); err != nil {
			return err
		}
		// Those put on a list since, and no others, for the intake waits for
		// this: nothing comes into a piece whose time is over. From here on
		// nobody can put one of the piece on a list, nor look for one and not
		// find it.
		late, err := waitForTurn(ctx, tx)
		if err != nil {
			return err
		}
		late = slices.DeleteFunc(late, func(id string) bool { _, seen := slices.BinarySearch(kept, id); return seen })
		if err := keepWaiting(ctx, tx, piece, now, late); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `ALTER TABLE `+holdsTable+` DETACH PARTITION analysis.`+holdPieceName(piece)); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE analysis.comment_hold_pieces SET detached_at = now() WHERE piece = $1`, piece)
		if err == nil && tag.RowsAffected() != 1 {
			err = errors.New("the piece wasn't looked up")
		}
		return err
	})
	if lockTimedOut(err) {
		return 0, true, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("held comments: piece %s: %w", holdPieceName(piece), err)
	}
	dropped, err = s.finishDrop(ctx, piece)
	return dropped, false, err
}

// FinishDrops drops the pieces a stopped run had taken out of the table.
func (s *Store) FinishDrops(ctx context.Context) (pieces int, err error) {
	rows, err := s.DB.Query(ctx, `SELECT piece FROM analysis.comment_hold_pieces WHERE detached_at IS NOT NULL AND dropped_at IS NULL ORDER BY piece`)
	if err != nil {
		return 0, fmt.Errorf("held comments: %w", err)
	}
	left, err := pgx.CollectRows(rows, pgx.RowTo[time.Time])
	if err != nil {
		return 0, fmt.Errorf("held comments: %w", err)
	}
	for _, p := range left {
		if _, err := s.finishDrop(ctx, p); err != nil {
			return pieces, err
		}
		pieces++
	}
	return pieces, nil
}

// finishDrop drops a piece that is out of the table. What stays of it: that a
// comment was deleted (in its rank), when a waiting picture's comment was
// published (in the picture's job), and how many of the sample had no room.
func (s *Store) finishDrop(ctx context.Context, piece time.Time) (n int64, err error) {
	name := "analysis." + holdPieceName(piece)
	changed := false
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT c.n, c.n > k.same + k.newer FROM analysis.comment_hold_pieces k,
			(SELECT count(*) AS n FROM `+name+`) c WHERE k.piece = $1 FOR UPDATE OF k`, piece).Scan(&n, &changed); err != nil {
			return err
		}
		if changed {
			bounds := fmt.Sprintf("('%s') TO ('%s')", piece.UTC().Format(time.RFC3339), piece.UTC().Add(holdPiece).Format(time.RFC3339))
			if piece.Equal(HoldsFirst) {
				bounds = "(MINVALUE) TO ('" + holdsFirstUntil + "')"
			}
			if _, err := tx.Exec(ctx, "ALTER TABLE "+holdsTable+" ATTACH PARTITION "+name+" FOR VALUES FROM "+bounds); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE analysis.comment_hold_pieces SET detached_at = NULL WHERE piece = $1`, piece)
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO analysis.comment_ranks (content_id, post_id, platform, score, counted_at)
			SELECT content_id, post_id, platform, $1, observed_at FROM `+name+` WHERE status = 'deleted'
			ON CONFLICT (content_id) DO UPDATE SET score = EXCLUDED.score, updated_at = now()`, rankDeleted); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE analysis.media_jobs m SET owner_created_at = h.created_at FROM `+name+` h
			WHERE m.owner_content_id = h.content_id AND m.state <> 'done'`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE analysis.comment_hold_pieces SET dropped_at = now(), dropped = $2,
			left_out = coalesce((SELECT jsonb_object_agg(platform, n) FROM (SELECT platform, count(*) AS n FROM `+name+`
				WHERE left_out AND read_at IS NULL AND status = 'visible' GROUP BY 1) p), '{}') WHERE piece = $1`, piece, n); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DROP TABLE `+name)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("held comments: piece %s: %w", holdPieceName(piece), err)
	}
	if changed {
		return 0, ErrPieceChanged
	}
	return n, nil
}

// The comments among their post's top ones that aren't here
// (analysis.comment_fetches): the ranking puts them there, the fetching job
// looks them up in ClickHouse and has them read.

// fetchWaits is how long a comment ClickHouse didn't have waits before it is
// looked up again; after the last it isn't any more.
var fetchWaits = []time.Duration{10 * time.Minute, time.Hour, 6 * time.Hour, 24 * time.Hour, 72 * time.Hour}

// DueFetches gives up to n comments to be looked up now, the longest due
// first. One that has come here since is taken off the list.
func (s *Store) DueFetches(ctx context.Context, n int) ([]string, error) {
	var ids []string
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if err := holdsByIndex(ctx, tx); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `WITH due AS MATERIALIZED (SELECT content_id, next_at FROM analysis.comment_fetches WHERE next_at <= now() ORDER BY next_at LIMIT $1),
			here AS MATERIALIZED (SELECT content_id FROM due d WHERE EXISTS (SELECT 1 FROM analysis.content_index i WHERE i.content_id = d.content_id)
				OR EXISTS (SELECT 1 FROM analysis.comment_holds h WHERE h.content_id = d.content_id)),
			gone AS (DELETE FROM analysis.comment_fetches f USING here WHERE f.content_id = here.content_id)
			SELECT content_id FROM due WHERE NOT EXISTS (SELECT 1 FROM here WHERE here.content_id = due.content_id) ORDER BY next_at`, n)
		if err != nil {
			return err
		}
		ids, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("comments to fetch: %w", err)
	}
	return ids, nil
}

// ReadFetched stores comments fetched from ClickHouse to be read as top ones or
// as part of the sample (through Ingest, with plan), under the post their counts
// name, which can have another ID than when ClickHouse got them, and takes them
// off the list.
func (s *Store) ReadFetched(ctx context.Context, items []*core.Item, as string, plan Planner) (read map[string]map[string]int, err error) {
	read = map[string]map[string]int{}
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.ContentID
	}
	posts := map[string]string{}
	rows, err := s.DB.Query(ctx, `SELECT content_id, post_id FROM analysis.comment_ranks WHERE content_id = ANY($1)`, ids)
	if err != nil {
		return nil, fmt.Errorf("comments fetched: %w", err)
	}
	var id, post string
	if _, err := pgx.ForEachRow(rows, []any{&id, &post}, func() error { posts[id] = post; return nil }); err != nil {
		return nil, fmt.Errorf("comments fetched: %w", err)
	}
	for _, it := range items {
		if p := posts[it.ContentID]; p != "" && p != it.ThreadID {
			if it.ParentID == it.ThreadID {
				it.ParentID = p
			}
			it.ThreadID = p
		}
		it.ReadAs = as
	}
	if as == core.ReadTop {
		// Without room their posts are ranked, and they are fetched, again.
		if items, _, err = s.setTopsAside(ctx, items, func(it *core.Item) string { return it.ThreadID }, plan); err != nil {
			return nil, fmt.Errorf("comments fetched: %w", err)
		}
	}
	for _, group := range groupByPlatform(items) {
		st, err := s.Ingest(ctx, group, plan)
		if err != nil {
			return nil, fmt.Errorf("comments fetched: %w", err)
		}
		read[group[0].Platform] = st.Reads
	}
	if _, err := s.DB.Exec(ctx, `DELETE FROM analysis.comment_fetches WHERE content_id = ANY($1)`, ids); err != nil {
		return nil, fmt.Errorf("comments fetched: %w", err)
	}
	return read, nil
}

// FetchesMissed puts comments ClickHouse doesn't have off to later. After the
// last wait they stay on the list and are looked up no more.
func (s *Store) FetchesMissed(ctx context.Context, ids []string) error {
	waits := make([]float64, len(fetchWaits))
	for i, w := range fetchWaits {
		waits[i] = w.Seconds()
	}
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.comment_fetches SET tries = tries + 1,
		next_at = CASE WHEN tries < cardinality($2::float8[]) THEN now() + make_interval(secs => ($2::float8[])[tries + 1]) ELSE 'infinity' END
		WHERE content_id = ANY($1)`, ids, waits); err != nil {
		return fmt.Errorf("comments to fetch: %w", err)
	}
	return nil
}
