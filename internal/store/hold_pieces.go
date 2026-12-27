package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// The comments held unread (analysis.comment_holds) in pieces
// (analysis.comments.pieces): one table for each holdPiece of time, so that
// what isn't needed here any more goes with its whole table, and its disk is
// free at once. Deleting rows would give none back. All of them together are
// analysis.comment_holds still, so whoever reads a held comment by its ID, its
// author or its page reads as before.
//
//   - The list from before the table was put in pieces is its first piece.
//   - A comment is in the piece of when its text last came: one that comes
//     again with something new moves there (queueHold). So nothing new is
//     written to an older piece, but for what became of a comment: read,
//     deleted, its author erased, its post's other ID.
//   - A content ID is unique in a piece, not in the table: PostgreSQL has no
//     unique key over several. Two copies need the same comment handled twice
//     at once where a new piece begins; readers take that.
//
// Whether the table is in pieces is what the database says, not the setting:
// each batch looks (holdsPlace), so the pods of a restart agree.

const (
	// holdPiece is the time one piece takes in. It divides a day, so no
	// piece holds comments of two Iraqi days.
	holdPiece = 3 * time.Hour
	// holdPiecesAhead is how far ahead pieces are made: the next one, since
	// each look for a comment goes through all of them. A batch that finds
	// none for its time makes it (holdsPlace).
	holdPiecesAhead = holdPiece

	holdsTable = "analysis.comment_holds"
	// holdsFirst is the list from before the table was in pieces.
	holdsFirst = "comment_holds_first"
	// holdsFirstCheck lets PostgreSQL take the first piece in without
	// reading it: every row in it is from before any piece.
	holdsFirstCheck = "comment_holds_first_piece"
	// holdsFirstUntil is before any piece's start.
	holdsFirstUntil = "2020-01-01 00:00:00+00"
	// holdsLock is the advisory lock of the job that puts the table in
	// pieces: one replica at a time.
	holdsLock = 4_200_174
)

// holdsLockTimeout ends a wait for the whole table: everybody who writes to
// it waits behind it for that long.
const holdsLockTimeout = "SET LOCAL lock_timeout = '3s'"

// holdPlace is where a comment held now is written.
type holdPlace struct {
	table string    // the piece's own table; the whole table when it isn't in pieces
	piece time.Time // when the piece starts; zero when the table isn't in pieces
	// earlier are the batch's comments held in an earlier piece.
	earlier map[string]bool
}

// holdPieceOf is when the piece of a time starts.
func holdPieceOf(t time.Time) time.Time { return t.UTC().Truncate(holdPiece) }

// HoldsFirst stands for the first piece, the list from before the table was in
// pieces, where a piece is named by its start. In analysis.comment_hold_pieces
// it is the year 1.
var HoldsFirst time.Time

// holdPieceName is the table of the piece a time is in.
func holdPieceName(t time.Time) string {
	if t.Equal(HoldsFirst) {
		return holdsFirst
	}
	return "comment_holds_p" + holdPieceOf(t).Format("2006010215")
}

// holdsPlace says where the comments of a batch (ids) are held. The table
// stays as it is found until the batch is done.
func holdsPlace(ctx context.Context, tx pgx.Tx, now time.Time, ids []string) (holdPlace, error) {
	if _, err := tx.Exec(ctx, "LOCK TABLE "+holdsTable+" IN ROW EXCLUSIVE MODE"); err != nil {
		return holdPlace{}, fmt.Errorf("held comments: %w", err)
	}
	start := holdPieceOf(now)
	var pieces, made bool
	if err := tx.QueryRow(ctx, `SELECT relkind = 'p', to_regclass('analysis.' || $1) IS NOT NULL FROM pg_class WHERE oid = '`+holdsTable+`'::regclass`,
		holdPieceName(start)).Scan(&pieces, &made); err != nil {
		return holdPlace{}, fmt.Errorf("held comments: %w", err)
	}
	if !pieces {
		return holdPlace{table: holdsTable}, nil
	}
	if !made {
		if _, err := makeHoldPieces(ctx, tx, start, start); err != nil {
			return holdPlace{}, err
		}
	}
	at := holdPlace{table: "analysis." + holdPieceName(start), piece: start, earlier: map[string]bool{}}
	// Asked once for the batch: most comments are new, and a look for each in
	// every piece took as long as all the rest of its work.
	rows, err := tx.Query(ctx, `SELECT content_id FROM `+holdsTable+` WHERE content_id = ANY($1) AND piece < $2`, ids, start)
	if err != nil {
		return holdPlace{}, fmt.Errorf("held comments: %w", err)
	}
	var id string
	if _, err := pgx.ForEachRow(rows, []any{&id}, func() error { at.earlier[id] = true; return nil }); err != nil {
		return holdPlace{}, fmt.Errorf("held comments: %w", err)
	}
	return at, nil
}

// holdsByIndex keeps a transaction that looks up single held comments from
// reading the whole table. With one look into each piece for every comment,
// PostgreSQL can take the whole table to be the cheaper way, which it isn't:
// it is mostly not in memory.
func holdsByIndex(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `SELECT set_config('enable_seqscan', 'off', true) FROM pg_class WHERE oid = '`+holdsTable+`'::regclass AND relkind = 'p'`)
	return err
}

// makeHoldPieces makes the pieces that start from first to last, as far as
// they aren't there, and says how many it made.
func makeHoldPieces(ctx context.Context, tx pgx.Tx, first, last time.Time) (int, error) {
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", partitionLock); err != nil {
		return 0, err
	}
	n := 0
	for start := first; !start.After(last); start = start.Add(holdPiece) {
		name := holdPieceName(start)
		var made bool
		if err := tx.QueryRow(ctx, `SELECT to_regclass('analysis.' || $1) IS NOT NULL`, name).Scan(&made); err != nil {
			return n, err
		}
		if made {
			continue
		}
		// Made on its own and then taken in: that waits for no writer.
		if _, err := tx.Exec(ctx, fmt.Sprintf(`CREATE TABLE analysis.%[1]s (LIKE %[2]s INCLUDING DEFAULTS, PRIMARY KEY (content_id));
			CREATE INDEX ON analysis.%[1]s (author_key) WHERE author_key IS NOT NULL;
			CREATE INDEX ON analysis.%[1]s (source_id);
			CREATE INDEX ON analysis.%[1]s (created_at);
			ALTER TABLE %[2]s ATTACH PARTITION analysis.%[1]s FOR VALUES FROM ('%[3]s') TO ('%[4]s')`,
			name, holdsTable, start.Format(time.RFC3339), start.Add(holdPiece).Format(time.RFC3339))); err != nil {
			return n, fmt.Errorf("held comments: piece %s: %w", name, err)
		}
		n++
	}
	return n, nil
}

// HoldPieces puts the held comments' table in pieces, once, and then makes the
// piece of now and the next one; it says how many it made. The first time it reads
// the whole table (nobody waits for that), then swaps the names, for which it
// waits at most 3 seconds and otherwise leaves it to its next run. A version
// from before this one can't hold a comment in a table in pieces.
func (s *Store) HoldPieces(ctx context.Context, now time.Time) (made int, err error) {
	c, err := s.DB.Acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer c.Release()
	var mine bool
	if err := c.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", holdsLock).Scan(&mine); err != nil || !mine {
		return 0, err
	}
	defer func() {
		if _, uerr := c.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", holdsLock); uerr != nil {
			err = errors.Join(err, uerr)
		}
	}()
	var pieces, check, valid bool
	if err := c.QueryRow(ctx, `SELECT c.relkind = 'p', k.oid IS NOT NULL, coalesce(k.convalidated, false)
		FROM pg_class c LEFT JOIN pg_constraint k ON k.conrelid = c.oid AND k.conname = $1
		WHERE c.oid = '`+holdsTable+`'::regclass`, holdsFirstCheck).Scan(&pieces, &check, &valid); err != nil {
		return 0, err
	}
	first := holdPieceOf(now)
	if pieces {
		err := pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
			made, err = makeHoldPieces(ctx, tx, first, first.Add(holdPiecesAhead))
			return err
		})
		return made, err
	}
	if !check {
		// It holds for every row a pod writes until then, so it can stay
		// however long the rest takes.
		if err := pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, holdsLockTimeout+`; ALTER TABLE `+holdsTable+` ADD CONSTRAINT `+holdsFirstCheck+
				` CHECK (piece < '`+holdsFirstUntil+`') NOT VALID`)
			return err
		}); err != nil {
			return 0, fmt.Errorf("held comments: %w", err)
		}
	}
	if !valid {
		if _, err := c.Exec(ctx, `ALTER TABLE `+holdsTable+` VALIDATE CONSTRAINT `+holdsFirstCheck); err != nil {
			return 0, fmt.Errorf("held comments: %w", err)
		}
	}
	err = pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, holdsLockTimeout+`;
			ALTER TABLE `+holdsTable+` RENAME TO `+holdsFirst+`;
			CREATE TABLE `+holdsTable+` (LIKE analysis.`+holdsFirst+` INCLUDING DEFAULTS) PARTITION BY RANGE (piece);
			ALTER TABLE `+holdsTable+` ATTACH PARTITION analysis.`+holdsFirst+` FOR VALUES FROM (MINVALUE) TO ('`+holdsFirstUntil+`')`); err != nil {
			return err
		}
		made, err = makeHoldPieces(ctx, tx, first, first)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("held comments: put in pieces: %w", err)
	}
	return made, nil
}
