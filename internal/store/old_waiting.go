package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// The old comments that wait for a reading nothing pays for go back to those
// held unread (analysis.comments.old_waiting; the master, 2 January 2027): they
// were most of the list, and kept it full for good. OldUnread gives them with
// what the proof in ClickHouse needs, HoldOld moves them. Their ways back are
// those of every held comment: the ranking, and ReadFetched for the sample.

// OldUnread is an old comment that waits for its reading.
type OldUnread struct {
	Item core.Item // as loadItems gives it, for what this needs of it
	// Full: it is one of the set read in full (core.OldFull).
	Full bool
	// Busy: it stays for now. It is on its way to the AI, was read before, or
	// a picture of it waits.
	Busy bool

	firstSeen time.Time
	textHash  []byte
}

// Observed is when its record was seen by the collector, at the latest.
func (c OldUnread) Observed() time.Time { return observedBy(c.Item.Version, c.firstSeen) }

// observedBy is when a record first stored at a time was seen by the collector,
// at the latest: its version is that time in microseconds, and a comment held
// first was stored long after.
func observedBy(version int64, stored time.Time) time.Time {
	if at := time.UnixMicro(version); at.Year() >= 2020 && at.Before(stored) {
		return at
	}
	return stored
}

// oldFree is that an old comment waiting (its entry q, its index row i, its item
// c) has nothing else going on: no request or claim, no reading, no other
// entry, no failure kept, no picture that waits. One of the set read in full
// has a place of its own in the list (core.OldFull).
var oldFree = fmt.Sprintf(`(i.state = 'queued' AND i.analyzed_hash IS NULL AND i.visible AND c.status = 'visible' AND c.content_version > 0
	AND c.thread_id <> '' AND q.old_order <> %d AND q.request_id IS NULL AND (q.lease_until IS NULL OR q.lease_until < now())
	AND NOT EXISTS (SELECT 1 FROM analysis.analyses a WHERE a.created_at = i.created_at AND a.content_id = i.content_id)
	AND NOT EXISTS (SELECT 1 FROM analysis.analysis_queue o WHERE o.content_id = q.content_id AND o.route <> q.route)
	AND NOT EXISTS (SELECT 1 FROM analysis.media_waits w WHERE w.content_id = q.content_id)
	AND NOT EXISTS (SELECT 1 FROM analysis.dead_letters d WHERE d.content_id = q.content_id)
	AND NOT EXISTS (SELECT 1 FROM analysis.media_jobs m WHERE m.owner_content_id = q.content_id AND m.state = 'pending'))`, core.OldFull)

// oldEntry is that an entry q is an old comment's.
var oldEntry = fmt.Sprintf(`q.route = '%s' AND q.priority = %d AND split_part(q.content_id, ':', 2) <> 'post'`, core.RouteComment, core.PriorityHistory)

// OldUnread looks at the next n entries of the list by ID after one, and gives
// the old comments among them; last is the last ID looked at, "" at the end.
func (s *Store) OldUnread(ctx context.Context, after string, n int) (out []OldUnread, last string, err error) {
	err = pgx.BeginTxFunc(ctx, s.DB, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, byIndexOnly); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(content_id), '') FROM (
				SELECT content_id FROM analysis.analysis_queue WHERE content_id > $1 ORDER BY content_id LIMIT $2) x`, after, n).Scan(&last); err != nil || last == "" {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT c.content_id, c.created_at, c.platform, c.kind, c.source_id, coalesce(c.thread_id, ''), coalesce(c.text, ''),
				c.content_version, coalesce(c.read_reason, ''), c.first_seen_at, i.text_hash, q.old_order = $3, coalesce(`+oldFree+`, false)
			FROM analysis.analysis_queue q
			JOIN analysis.content_index i ON i.content_id = q.content_id
			JOIN analysis.content_items c ON c.created_at = i.created_at AND c.content_id = i.content_id
			WHERE q.content_id > $1 AND q.content_id <= $2 AND `+oldEntry+` AND c.kind <> 'post' ORDER BY q.content_id`, after, last, core.OldFull)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (c OldUnread, err error) {
			var free bool
			err = r.Scan(&c.Item.ContentID, &c.Item.CreatedAt, &c.Item.Platform, &c.Item.Kind, &c.Item.SourceID, &c.Item.ThreadID, &c.Item.Text,
				&c.Item.Version, &c.Item.ReadReason, &c.firstSeen, &c.textHash, &c.Full, &free)
			c.Busy = !free
			return c, err
		})
		return err
	})
	if err != nil {
		return nil, "", fmt.Errorf("old comments waiting: %w", err)
	}
	return out, last, nil
}

// HoldOld puts old comments that wait, and that ClickHouse was just found to
// have, back among those held unread, and says how many: those that are still
// as they were then. Whoever works on one now keeps it on the list.
//
// A comment held before, until it was to be read, is held again where it was;
// any other goes to the piece of now with its record made anew. Its text leaves
// with that piece, once that is proven (DropPiece). The post of one that was to
// be read as one of its top ones joins those whose top comments wait for room
// (RankLater).
func (s *Store) HoldOld(ctx context.Context, cs []OldUnread, now time.Time) (moved int64, err error) {
	if len(cs) == 0 {
		return 0, nil
	}
	ids, hashes, versions := make([]string, len(cs)), make([][]byte, len(cs)), make([]int64, len(cs))
	stored := map[string]time.Time{}
	for i, c := range cs {
		ids[i], hashes[i], versions[i] = c.Item.ContentID, c.textHash, c.Item.Version
		stored[c.Item.ContentID] = c.firstSeen
	}
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		moved = 0
		if _, err := tx.Exec(ctx, byIndexOnly); err != nil {
			return err
		}
		if err := holdsByIndex(ctx, tx); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT i.content_id, i.created_at, c.thread_id, coalesce(c.read_reason, '') = 'top'
			FROM unnest($1::text[], $2::bytea[], $3::bigint[]) AS k(id, hash, version)
			JOIN analysis.content_index i ON i.content_id = k.id AND i.text_hash = k.hash
			JOIN analysis.content_items c ON c.created_at = i.created_at AND c.content_id = i.content_id AND c.content_version = k.version
			JOIN analysis.analysis_queue q ON q.content_id = i.content_id AND `+oldEntry+`
			WHERE `+oldFree+` ORDER BY i.content_id FOR UPDATE OF i, q SKIP LOCKED`, ids, hashes, versions)
		if err != nil {
			return err
		}
		var ids, tops, posts []string
		var ats []time.Time
		var id, post string
		var at time.Time
		var top bool
		if _, err := pgx.ForEachRow(rows, []any{&id, &at, &post, &top}, func() error {
			ids, ats = append(ids, id), append(ats, at)
			if top {
				tops, posts = append(tops, id), append(posts, post)
			}
			return nil
		}); err != nil || len(ids) == 0 {
			return err
		}
		items, err := loadItems(ctx, tx, ats, ids)
		if err != nil {
			return err
		}
		place, err := holdsPlace(ctx, tx, now, ids)
		if err != nil {
			return err
		}
		place.unranked = true
		share := s.commentShare()
		b := &pgx.Batch{}
		for _, id := range ids {
			it, ok := items[id]
			if !ok {
				return fmt.Errorf("an old comment without its item")
			}
			it.ObservedAt, it.ReadReason = observedBy(it.Version, stored[id]), ""
			// As a comment that comes has them, for the record to be the same.
			if len(it.Hashtags) == 0 {
				it.Hashtags = nil
			}
			if len(it.MediaIDs) == 0 {
				it.MediaIDs = nil
			}
			if len(it.RemoveSpans) == 0 {
				it.RemoveSpans = nil
			}
			if err := queueHold(b, &it, core.InSample(id, share), s.ShortHolds, place); err != nil {
				return err
			}
		}
		b.Queue(`UPDATE `+holdsTable+` SET read_at = NULL WHERE content_id = ANY($1) AND read_at IS NOT NULL`, ids)
		if len(tops) > 0 {
			slices.Sort(posts)
			queueTopsLater(b, tops, slices.Compact(posts))
		}
		b.Queue(`DELETE FROM analysis.embed_queue WHERE content_id = ANY($1)`, ids)
		const of = `unnest($1::timestamptz[], $2::text[]) AS k(at, id)`
		b.Queue(`DELETE FROM analysis.replaced_writers x USING `+of+` WHERE x.created_at = k.at AND x.content_id = k.id`, ats, ids)
		b.Queue(`DELETE FROM analysis.analysis_queue WHERE content_id = ANY($1)`, ids)
		b.Queue(`DELETE FROM analysis.content_items x USING `+of+` WHERE x.created_at = k.at AND x.content_id = k.id`, ats, ids)
		if err := tx.SendBatch(ctx, b).Close(); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM analysis.content_index x USING `+of+` WHERE x.created_at = k.at AND x.content_id = k.id
			AND EXISTS (SELECT 1 FROM `+holdsTable+` h WHERE h.content_id = k.id AND h.status = 'visible' AND h.read_at IS NULL)`, ats, ids)
		if err != nil {
			return err
		}
		if moved = tag.RowsAffected(); moved != int64(len(ids)) {
			return fmt.Errorf("%d were to be held again, %d are", len(ids), moved)
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("old comments waiting: %w", err)
	}
	return moved, nil
}

// queueTopsLater notes that these top comments are old and wait, and puts their
// posts (sorted) on the list of those that do.
func queueTopsLater(b *pgx.Batch, ids, posts []string) {
	// Whoever counts one now goes first: it is only fetched once more then.
	b.Queue(`UPDATE analysis.comment_ranks r SET is_old = true FROM (SELECT content_id FROM analysis.comment_ranks
			WHERE content_id = ANY($1) AND NOT is_old ORDER BY content_id FOR UPDATE SKIP LOCKED) k WHERE r.content_id = k.content_id`, ids)
	b.Queue(`INSERT INTO analysis.comment_rank_later (post_id) SELECT unnest($1::text[]) ON CONFLICT (post_id) DO NOTHING`, posts)
}

// OldPass is one pass over the old comments waiting (analysis.old_comment_passes).
type OldPass struct {
	Started time.Time
	// SetAside: it moves them; otherwise it only counts.
	SetAside bool
	// After is the last ID looked at.
	After string
	// Comments are the old ones waiting. Of them stay: Pages for the page or
	// post they are on, Named for what their text names, Busy for now. Of the
	// others ClickHouse has There, another text of Other, and not Missing.
	// Moved are held again.
	Comments, Pages, Named, Busy, There, Other, Missing, Moved int64
}

// How long after its start a pass is followed by the next: one that moves them
// takes those that couldn't go; the count alone is a look beforehand.
const (
	oldPassEvery  = 24 * time.Hour
	oldCountEvery = 7 * 24 * time.Hour
)

// OpenOldPass gives the pass of this kind under way or, when it is time for one,
// a new one; nil otherwise.
func (s *Store) OpenOldPass(ctx context.Context, now time.Time, setAside bool) (*OldPass, error) {
	p := OldPass{SetAside: setAside}
	var ended *time.Time
	err := s.DB.QueryRow(ctx, `SELECT started_at, after_id, comments, pages, named, busy, there, other, missing, moved, ended_at
		FROM analysis.old_comment_passes WHERE set_aside = $1 ORDER BY started_at DESC LIMIT 1`, setAside).
		Scan(&p.Started, &p.After, &p.Comments, &p.Pages, &p.Named, &p.Busy, &p.There, &p.Other, &p.Missing, &p.Moved, &ended)
	every := oldCountEvery
	if setAside {
		every = oldPassEvery
	}
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return nil, fmt.Errorf("old comments waiting: %w", err)
	case ended == nil:
		return &p, nil
	case now.Before(p.Started.Add(every)):
		return nil, nil
	}
	p = OldPass{SetAside: setAside, Started: now.UTC().Truncate(time.Microsecond)}
	if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.old_comment_passes (started_at, set_aside) VALUES ($1, $2)`, p.Started, setAside); err != nil {
		return nil, fmt.Errorf("old comments waiting: %w", err)
	}
	return &p, nil
}

// SaveOldPass keeps how far a pass has come, and that it has ended.
func (s *Store) SaveOldPass(ctx context.Context, p OldPass, ended *time.Time) error {
	if _, err := s.DB.Exec(ctx, `UPDATE analysis.old_comment_passes SET after_id = $2, comments = $3, pages = $4, named = $5, busy = $6,
			there = $7, other = $8, missing = $9, moved = $10, ended_at = $11 WHERE started_at = $1`,
		p.Started, p.After, p.Comments, p.Pages, p.Named, p.Busy, p.There, p.Other, p.Missing, p.Moved, ended); err != nil {
		return fmt.Errorf("old comments waiting: %w", err)
	}
	return nil
}

// FollowedPages lists whose comments stay on the list however old they are: the
// pages clients have and watch, those of the portal's sets too while these don't
// count yet (analysis.client_sources.apply), and the accounts and posts whose
// comments are all read, in every form of their IDs.
func (s *Store) FollowedPages(ctx context.Context) ([]string, error) {
	rows, err := s.DB.Query(ctx, `SELECT source_id FROM analysis.client_sources
		UNION SELECT account_id FROM analysis.portal_sources WHERE removed_at IS NULL
		UNION SELECT key FROM analysis.full_read_set`)
	if err != nil {
		return nil, fmt.Errorf("pages followed: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("pages followed: %w", err)
	}
	var out []string
	for _, id := range ids {
		out = append(out, core.AccountForms(id)...)
	}
	return out, nil
}
