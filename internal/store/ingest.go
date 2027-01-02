package store

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/location"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// Plan says how an item is queued, and why it is read: core.ReadPost for
// a post; for a comment always read, core.ReadBrand or core.ReadHot; ""
// for any other comment, which Ingest reads as top or sample, or holds.
type Plan struct {
	Route    string
	Lane     string
	Priority int
	Read     string
	// Looked: the comment's text was looked through for the names the
	// portal's organisations follow (D-112), and Names are those it holds
	// (NameFinder.Find), counted; ReadNames those of them that comments
	// are read for (NameFinder.Readable), while Store.NamesLimit is set.
	Looked    bool
	Names     []int64
	ReadNames []int64
	// NoRoom: the queue is full, so a comment that only the sample would
	// read is held unread instead (analysis.backpressure.hold_comments).
	NoRoom bool
	// Full: a comment of the set read in full (analysis.comments.full). One
	// that is held all the same, an old one, goes on that set's list
	// (ReadFull).
	Full bool
	// Place is an old item's place in line (analysis_queue.old_order) when it
	// isn't core.OldOrder's.
	Place int
	// NoWait: a post whose text names a client's brand. It is read at once,
	// not when its pictures and videos are (Store.PostWait), nor its
	// description (Store.TitleWait).
	NoWait bool
}

// Planner decides an item's route, lane and priority.
type Planner func(it *core.Item) Plan

// IngestStats counts what an ingest batch did.
type IngestStats struct {
	New, Edited, Unchanged, Skipped, Deleted, Suppressed int
	// NewFiles counts items that say what they said, with other pictures or
	// videos in their record: no edit, as the reading is of the text.
	NewFiles int
	// Refiled counts posts stored under their page's number that took
	// their real ID, and Moved comments sent again under another post
	// (refilePosts, core.Item.MovedPost).
	Refiled, Moved int
	// Redacted counts items fbs published as redacted. Their stored text,
	// media and results are kept, whatever analysis.erasure.mode (owner
	// D-098, the master, 20 Dec).
	Redacted int
	// Replaced counts items naming an erased account (D-098), stored with
	// its replacement ID in its place.
	Replaced int
	// Adopted counts items analysed from fbs's own topics arriving for the
	// first time through the contract: their stored analysis is published,
	// with no new AI call (the cut-over, decision 17).
	Adopted int
	// NotSampled counts new comments in none of the groups read (owner
	// D-093: brand, hot, top or the sample): counted per day and platform,
	// and held unread (analysis.comment_holds) while always_top is set,
	// else not stored.
	NotSampled int
	// LeftOut counts those of them that are in the sample and were held for
	// want of room in the queue (Plan.NoRoom).
	LeftOut int
	// Light counts the new comments of a light reading, by what it took
	// (core.Item.Selection).
	Light map[string]int
	// Reads counts the comments stored to be read, by reason (core.ReadBrand,
	// ReadHot, ReadTop, ReadSample).
	Reads map[string]int
	// Names counts the comments seen for the first time by the names the
	// portal's organisations follow (D-112, analysis.tracked_names.enabled).
	Names NameTotals
	// NamesNew and NamesHeld count the comments read only because they hold
	// one of them: as they came, and from those held.
	NamesNew, NamesHeld int64
	// Stale counts contract copies whose envelope.version is at or below
	// the stored one: the same reading again, or an older one (fbs's
	// version is the reading's time and only rises per item). Nothing is
	// written for them.
	Stale int
	// Audience counts the comment records for the comment network (D-101
	// L5a, analysis.audience.enabled).
	Audience AudienceStats
	// Labels counts the comment records' labels from the local detector,
	// by number of analysis.language_values (D-101 L2b,
	// analysis.dialect.enabled).
	Labels map[int16]int
}

// sampleCount is one Iraq day and platform's comment records: received,
// in the sample, and kept outside it because they take the real-time lane;
// and the new ones read by reason, and held.
type sampleCount struct {
	received, sampled, urgent     int
	brand, hot, top, sample, held int
}

type indexRow struct {
	createdAt time.Time
	textHash  []byte
	state     string
	visible   bool
	// version is the stored item's envelope.version: 0 for an item read
	// from fbs's own topics (fb.*), which carry none.
	version int64
	thread  string
	author  string
	media   []string
}

// newFiles reports whether the item says what it said when it was stored, with
// other pictures or videos in its record: Facebook's posts came without theirs
// until January 2027, and a collector may name them anew. The text is what is
// read, and what the files show is read on its own (analysis.media.v1), so it
// isn't paid for again. The stored list and hash stay as they are: requests
// under way and ClickHouse's readings are compared with them.
func (r indexRow) newFiles(it *core.Item) bool {
	return !slices.Equal(r.media, it.MediaIDs) && bytes.Equal(r.textHash, textnorm.InputHash(it.Kind, it.Text, r.media))
}

// takeWriter sets the writer of an item read again, in author_id and
// author_key alike, from the parameter $n: the item keeps its first one,
// unless it had none. On Facebook the ID of most commenters is a code that
// is another one a day later (the master, 25 Dec): taken again, it would
// part the two, so that an erasure misses the comment, and put an erased
// writer's new code over the replacement. An erased account's replacement
// does take the first one's place (Ingest).
func takeWriter(n int) string {
	return fmt.Sprintf(`author_id = coalesce(author_id, $%[1]d::text),
						author_key = CASE WHEN author_id IS NULL AND $%[1]d::text IS NOT NULL THEN convert_to($%[1]d::text, 'UTF8') ELSE author_key END`, n)
}

// Ingest stores a batch of items: new items are inserted and queued (or
// marked skipped when they have no text), edits update the text and are
// queued again, unchanged re-scrapes write nothing, deletions are marked
// and redactions are counted, keeping what is stored (owner D-098). Items
// of subjects erased before D-098 are dropped; items naming an account
// erased under D-098 are stored under its replacement ID.
func (s *Store) Ingest(ctx context.Context, items []*core.Item, plan Planner) (IngestStats, error) {
	var st IngestStats
	items = latest(items)
	if len(items) == 0 {
		return st, nil
	}
	months := make([]time.Time, 0, len(items))
	for _, it := range items {
		months = append(months, it.CreatedAt)
	}
	if err := s.EnsureMonths(ctx, months...); err != nil {
		return st, err
	}
	if s.AudienceEdges && slices.ContainsFunc(items, func(it *core.Item) bool { return it.Kind != core.KindPost }) {
		// Before the transaction: it takes a connection of its own, and with
		// every connection held by a batch each would wait for the others.
		s.noteAudienceSince(ctx)
	}
	var chosen []string // comments stored now, whose pictures may wait for it
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		st, chosen = IngestStats{Reads: map[string]int{}, Light: map[string]int{}}, nil
		// An erased account's content is stored under its replacement.
		replaced, gone, err := s.suppressItems(ctx, tx, items)
		if err != nil {
			return err
		}
		st.Replaced = replaced
		s.countReplaced("items", replaced)
		if items, st.Refiled, err = s.refilePosts(ctx, tx, items); err != nil {
			return err
		}
		erased, err := erasedSubjects(ctx, tx, items)
		if err != nil {
			return err
		}
		ids := make([]string, 0, len(items))
		for _, it := range items {
			ids = append(ids, it.ContentID)
		}
		existing := map[string]indexRow{}
		rows, err := tx.Query(ctx, `SELECT i.content_id, i.created_at, i.text_hash, i.state, i.visible, coalesce(c.content_version, 0),
				coalesce(c.thread_id, ''), coalesce(c.author_id, ''), coalesce(c.media_ids, '{}')
			FROM analysis.content_index i
			LEFT JOIN analysis.content_items c ON c.created_at = i.created_at AND c.content_id = i.content_id
			WHERE i.content_id = ANY($1) FOR UPDATE OF i`, ids)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			var r indexRow
			if err := rows.Scan(&id, &r.createdAt, &r.textHash, &r.state, &r.visible, &r.version, &r.thread, &r.author, &r.media); err != nil {
				rows.Close()
				return err
			}
			existing[id] = r
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		kept, err := sameWriters(ctx, tx, items, existing)
		if err != nil {
			return err
		}
		st.Replaced += kept
		s.countReplaced("items", kept)
		var left map[string]bool // read before, with the same text, and not here any more
		if s.ReadGoes {
			var away []*core.Item
			for _, it := range items {
				if _, ok := existing[it.ContentID]; !ok && it.Kind != core.KindPost && it.Status == core.StatusVisible && !gone[it.ContentID] {
					away = append(away, it)
				}
			}
			if left, err = leftUnchanged(ctx, tx, away); err != nil {
				return err
			}
		}
		b := &pgx.Batch{}
		var adopt []*core.Item
		var moved []itemKey
		now := time.Now().UTC()
		var holds holdPlace // where comments are held, once one is
		share := s.commentShare()
		type dayPlatform struct {
			day      string
			platform string
		}
		counts := map[dayPlatform]*sampleCount{}
		accounts := map[string]core.Account{}
		// What the authors' display names state about where they are
		// (D-101), every visible item's, before the comment sample.
		names := map[string][]location.Observation{}
		// Who comments on whose posts (D-101 L5a): every visible comment
		// record's row, before the comment sample.
		var edges []audienceEdge
		// Comments not stored yet, by the tracked names they hold.
		byNames := nameBatch{s: s, tx: tx, day: now.In(s.Loc).Format(time.DateOnly), ids: ids}
		for _, it := range items {
			if gone[it.ContentID] {
				// Filed as a post under an erased account's own number.
				st.Suppressed++
				continue
			}
			if erased["author:"+hex.EncodeToString(it.AuthorKey)] && len(it.AuthorKey) > 0 || erased["source:"+it.SourceID] {
				st.Suppressed++
				continue
			}
			ex, seen := existing[it.ContentID]
			switch it.Status {
			case core.StatusRedacted:
				// Owner D-098 (the master, 20 Dec): a redaction keeps the
				// stored text, media and results, held or not, whatever
				// the mode, and never overwrites them with the blank.
				// fbs's comments carry no author name, handle or picture
				// here (only a hashed key), so nothing else goes.
				if seen {
					st.Redacted++
				}
				continue
			case core.StatusDeleted:
				if seen && ex.visible {
					b.Queue(`UPDATE analysis.content_items SET status = 'deleted', last_seen_at = $3
						WHERE created_at = $1 AND content_id = $2 AND status = 'visible'`, ex.createdAt, it.ContentID, now)
					b.Queue(`UPDATE analysis.content_index SET visible = false, updated_at = now() WHERE content_id = $1`, it.ContentID)
					st.Deleted++
				} else if !seen && s.CommentTop > 0 && it.Kind != core.KindPost {
					// A held comment deleted: kept, marked, never read.
					b.Queue(`UPDATE analysis.comment_holds SET status = 'deleted', updated_at = now()
						WHERE content_id = $1 AND status = 'visible'`, it.ContentID)
					if s.HoldsGo { // it may not be here any more
						b.Queue(`INSERT INTO analysis.comment_ranks (content_id, post_id, platform, score, counted_at) SELECT $1, $2, $3, $4, $5 WHERE $2 <> ''
							ON CONFLICT (content_id) DO UPDATE SET score = EXCLUDED.score, updated_at = now()`,
							it.ContentID, it.ThreadID, it.Platform, rankDeleted, it.ObservedAt)
					}
				}
				if s.CommentTop > 0 && it.Kind != core.KindPost && it.ThreadID != "" {
					// Its place among the post's top comments is free.
					b.Queue(`INSERT INTO analysis.comment_rank_todo (post_id) VALUES ($1) ON CONFLICT (post_id) DO NOTHING`, it.ThreadID)
				}
				continue
			}
			if it.AuthorNameRead && it.AuthorID != "" && !core.IsReplacementID(it.AuthorID) && !erased["source:"+it.AuthorID] &&
				!erased["author:"+hex.EncodeToString([]byte(it.AuthorID))] {
				if person := personOf(it); person != "" {
					names[person] = it.AuthorLocation
				}
			}
			if s.AudienceEdges && !erased["source:"+it.AuthorID] && !erased["author:"+hex.EncodeToString([]byte(it.AuthorID))] {
				if e, old, ok := s.audienceEdgeOf(it, now); old {
					st.Audience.Old++
				} else if ok {
					edges = append(edges, e)
				}
			}
			again := false // published again below
			if seen && core.IsReplacementID(it.AuthorID) && it.AuthorID != ex.author {
				// Its writer was erased since: the replacement takes their
				// place, whichever reading this is.
				b.Queue(`UPDATE analysis.content_items SET author_id = $3, author_key = convert_to($3, 'UTF8')
					WHERE created_at = $1 AND content_id = $2`, ex.createdAt, it.ContentID, it.AuthorID)
				for _, table := range []string{"analyses", "entity_mentions"} {
					b.Queue(`UPDATE analysis.`+table+` SET author_key = convert_to($3, 'UTF8')
						WHERE created_at = $1 AND content_id = $2 AND author_key IS NOT NULL`, ex.createdAt, it.ContentID, it.AuthorID)
				}
				again = true
			}
			if seen && it.Version >= ex.version && it.MovedPost(ex.thread) {
				// Sent again under its post's real ID, often as the same
				// reading: it moves there, and its result is published
				// again below.
				b.Queue(`UPDATE analysis.content_items SET thread_id = $4, parent_id = CASE WHEN parent_id = $3 THEN $4 ELSE parent_id END
					WHERE created_at = $1 AND content_id = $2`, ex.createdAt, it.ContentID, ex.thread, it.ThreadID)
				b.Queue(`UPDATE analysis.analysis_queue SET thread_id = $2 WHERE content_id = $1`, it.ContentID, it.ThreadID)
				again = true
				st.Moved++
			}
			if again {
				moved = append(moved, itemKey{createdAt: ex.createdAt, contentID: it.ContentID})
			}
			if seen && it.FromContract() && ex.version > 0 && it.Version <= ex.version {
				// The same reading again, or an older one (a redelivery, or a
				// backfill of an earlier scrape, such as the pilot's): its
				// text must not replace the newer one stored, nor be paid
				// for again. Items stored from fbs's own topics (version 0)
				// have no version to compare and go on as before.
				st.Stale++
				continue
			}
			if left[it.ContentID] {
				// It isn't paid for again; only its likes may be news.
				if s.CommentTop > 0 && it.Counted && it.ThreadID != "" {
					s.queueRank(b, core.CommentCounts{ContentID: it.ContentID, PostID: it.ThreadID, Platform: it.Platform,
						Score: it.Score, ObservedAt: it.ObservedAt}, true)
				}
				if it.ReadAs != "" {
					b.Queue(`UPDATE analysis.comment_holds SET read_at = now() WHERE content_id = $1 AND read_at IS NULL`, it.ContentID)
				}
				st.Unchanged++
				continue
			}
			pl := plan(it)
			read := pl.Read
			if it.Kind != core.KindPost {
				// Which comments are read (owner D-053, D-093): those naming
				// a tracked brand, those on a hot-tier account's posts, each
				// post's top comments (the ranking job: RankComments), then
				// a fixed share of the rest, by ID. A comment stored already
				// stays (its edits keep it current). Any other is counted
				// and held, unread, so it can still climb into the top.
				k := dayPlatform{now.In(s.Loc).Format(time.DateOnly), it.Platform}
				c := counts[k]
				if c == nil {
					c = &sampleCount{}
					counts[k] = c
				}
				inSample := core.InSample(it.ContentID, share)
				if it.Selection != "" && !seen && it.ReadAs == "" {
					st.Light[it.Selection]++
				}
				if it.ReadAs == "" {
					c.received++
					if inSample {
						c.sampled++
					}
				}
				if s.CommentTop > 0 && it.Counted && it.ThreadID != "" {
					s.queueRank(b, core.CommentCounts{ContentID: it.ContentID, PostID: it.ThreadID, Platform: it.Platform,
						Score: it.Score, ObservedAt: it.ObservedAt}, true)
				}
				// Its first time here: counted by the names it holds.
				first := pl.Looked && !seen && it.ReadAs == ""
				if first {
					held, err := byNames.isHeld(ctx, it.ContentID)
					if err != nil {
						return fmt.Errorf("tracked names: %w", err)
					}
					first = !held
				}
				byName := s.NamesLimit > 0 && len(pl.ReadNames) > 0
				leftOut := pl.NoRoom && inSample && s.CommentTop > 0 && it.ThreadID != ""
				extra := false
				switch {
				case seen:
					read = "" // its stored reason stands
				case read == core.ReadBrand || read == core.ReadHot:
				case pl.Priority == core.PriorityUrgent:
					// The real-time lane is always read (the pipeline's plan
					// also gives its reason, brand or hot).
				case it.ReadAs == core.ReadTop:
					read = core.ReadTop
				case it.ReadAs == core.ReadBrand && byName:
					// Held until now, and its turn has come (ReadHeldNames).
					read = core.ReadBrand
					pl.Priority = core.PriorityBackground
					byNames.counts.read(pl.ReadNames, true)
				case it.ReadAs != "" && (it.ReadAs != core.ReadSample || !inSample || leftOut):
					continue // no longer to be read
				case inSample && byName:
					read = core.ReadBrand // read either way: no part of the day's limit
				case inSample && !leftOut:
					read = core.ReadSample
					if share < 1 && pl.Priority == core.PriorityNormal {
						// The sample waits behind the comments always read.
						pl.Priority = core.PriorityBackground
					}
				default:
					extra = true
					if first && byName {
						ok, err := byNames.take(ctx, pl.ReadNames)
						if err != nil {
							return fmt.Errorf("tracked names: %w", err)
						}
						if ok {
							read = core.ReadBrand
							byNames.counts.read(pl.ReadNames, false)
							break
						}
					}
					st.NotSampled++
					if leftOut {
						st.LeftOut++
					}
					if first {
						byNames.counts.add(pl.Names, true)
					}
					if s.CommentTop > 0 && it.ThreadID != "" {
						if holds.table == "" {
							if holds, err = holdsPlace(ctx, tx, now, ids); err != nil {
								return err
							}
						}
						if err := queueHold(b, it, leftOut, s.ShortHolds, holds); err != nil {
							return err
						}
						if byName && s.nameWaits(it, first, now) {
							queueNameWaiting(b, it, pl.ReadNames)
						}
						if pl.Full {
							queueFullWaiting(b, it)
						}
						c.held++
					}
					continue
				}
				if first {
					byNames.counts.add(pl.Names, extra)
				}
				if !seen && !inSample && pl.Priority == core.PriorityUrgent {
					c.urgent++
				}
				if read != "" {
					st.Reads[read]++
					switch read {
					case core.ReadBrand:
						c.brand++
					case core.ReadHot:
						c.hot++
					case core.ReadTop:
						c.top++
					case core.ReadSample:
						c.sample++
					}
				}
			}
			// The accounts it names, by their latest name (a stored item's
			// only: a comment outside the sample isn't kept, nor are its
			// accounts).
			for _, a := range it.Accounts {
				if erased["source:"+a.ID] || erased["author:"+hex.EncodeToString([]byte(a.ID))] {
					continue // an erased account isn't named again (erasure mode apply)
				}
				if old, ok := accounts[a.ID]; ok {
					a.Handle, a.DisplayName, a.URL = firstOf(a.Handle, old.Handle), firstOf(a.DisplayName, old.DisplayName), firstOf(a.URL, old.URL)
				}
				accounts[a.ID] = a
			}
			hash := it.InputHash()
			analyzable := it.Analyzable()
			state, skip := "queued", (*string)(nil)
			if !analyzable {
				state = "skipped"
				r := "no_text"
				skip = &r
			}
			switch {
			case seen && it.FromContract() && ex.version == 0 && ex.state == "analyzed" && analyzable:
				// The cut-over (decision 17): the first contract version of an
				// item already analysed from fbs's own topics takes the
				// contract's fields and is not analysed again, whatever its
				// hash (the two paths word posts and name media slightly
				// differently); its stored analysis is published on
				// analysis.result.v1 below. Later versions are edits as usual.
				b.Queue(`UPDATE analysis.content_items SET text = $3, media_ids = $4, hashtags = $5, status = 'visible',
					skip_reason = NULL, last_seen_at = $6, tag_spans = $7, content_version = GREATEST(content_version, $8), depth = $9,
					`+takeWriter(10)+`,
					captions = coalesce($11, captions), captions_lang = coalesce($12, captions_lang),
					captions_source = coalesce($13, captions_source)
					WHERE created_at = $1 AND content_id = $2`,
					ex.createdAt, it.ContentID, nilIfEmpty(it.Text), it.MediaIDs, it.Hashtags, now, textnorm.SpansToInts(it.RemoveSpans),
					it.Version, it.Depth, nilIfEmpty(it.AuthorID), nilIfEmpty(it.Captions), nilIfEmpty(it.CaptionsLang),
					nilIfEmpty(it.CaptionsSource))
				b.Queue(`UPDATE analysis.content_index SET text_hash = $2, visible = true, updated_at = now() WHERE content_id = $1`,
					it.ContentID, hash)
				it.CreatedAt = ex.createdAt
				adopt = append(adopt, it)
				continue
			case seen && (bytes.Equal(ex.textHash, hash) || ex.newFiles(it)):
				if it.FromContract() && ex.version == 0 {
					// An item first read from fbs's own topics, not analysed
					// yet, now through the contract unchanged: it takes the
					// contract's version and fields, so its result is
					// published on analysis.result.v1 when it is analysed
					// (one analysed already is adopted above).
					b.Queue(`UPDATE analysis.content_items SET content_version = GREATEST(content_version, $3), depth = $4,
						`+takeWriter(5)+`, last_seen_at = $6
						WHERE created_at = $1 AND content_id = $2`,
						ex.createdAt, it.ContentID, it.Version, it.Depth, nilIfEmpty(it.AuthorID), now)
				} else if it.FromContract() && it.Version > ex.version {
					// A newer reading with the same text (only its captions,
					// say, changed): nothing to analyse, but its version is
					// kept, so an older reading arriving later is stale.
					b.Queue(`UPDATE analysis.content_items SET content_version = $3, last_seen_at = $4, `+takeWriter(5)+`
						WHERE created_at = $1 AND content_id = $2 AND content_version < $3`,
						ex.createdAt, it.ContentID, it.Version, now, nilIfEmpty(it.AuthorID))
				}
				if it.Captions != "" {
					// Same text, captions added or changed: kept for the
					// video's transcript.
					b.Queue(`UPDATE analysis.content_items SET captions = $3, captions_lang = $4, captions_source = $5
						WHERE created_at = $1 AND content_id = $2 AND captions IS DISTINCT FROM $3`,
						ex.createdAt, it.ContentID, it.Captions, nilIfEmpty(it.CaptionsLang), nilIfEmpty(it.CaptionsSource))
				}
				if len(it.RemoveSpans) > 0 {
					// Same text: keep the tag positions current (rows stored
					// before they were kept, or ranges the collector fixed).
					b.Queue(`UPDATE analysis.content_items SET tag_spans = $3 WHERE created_at = $1 AND content_id = $2
						AND tag_spans IS DISTINCT FROM $3`, ex.createdAt, it.ContentID, textnorm.SpansToInts(it.RemoveSpans))
				}
				if !ex.visible {
					// Seen again after a deletion: visible again.
					b.Queue(`UPDATE analysis.content_items SET status = 'visible', last_seen_at = $3
						WHERE created_at = $1 AND content_id = $2 AND status = 'deleted'`, ex.createdAt, it.ContentID, now)
					b.Queue(`UPDATE analysis.content_index SET visible = true, updated_at = now() WHERE content_id = $1`, it.ContentID)
				}
				if bytes.Equal(ex.textHash, hash) {
					st.Unchanged++
					continue
				}
				st.NewFiles++
				if s.PostWait.For > 0 || s.PostWait.NoText {
					// One that waits for its files waits for these.
					b.Queue(`UPDATE analysis.media_waits SET files = $2 WHERE content_id = $1`, it.ContentID, len(it.MediaIDs))
				}
				continue
			case seen:
				b.Queue(`UPDATE analysis.content_items SET text = $3, media_ids = $4, hashtags = $5, status = 'visible',
					skip_reason = $6, edit_count = edit_count + 1, last_seen_at = $7, tag_spans = $8,
					content_version = GREATEST(content_version, $9), depth = $10,
					`+takeWriter(11)+`,
					captions = coalesce($12, captions), captions_lang = coalesce($13, captions_lang),
					captions_source = coalesce($14, captions_source)
					WHERE created_at = $1 AND content_id = $2`,
					ex.createdAt, it.ContentID, nilIfEmpty(it.Text), it.MediaIDs, it.Hashtags, skip, now, textnorm.SpansToInts(it.RemoveSpans),
					it.Version, it.Depth, nilIfEmpty(it.AuthorID), nilIfEmpty(it.Captions), nilIfEmpty(it.CaptionsLang),
					nilIfEmpty(it.CaptionsSource))
				b.Queue(`UPDATE analysis.content_index SET text_hash = $2, state = $3, visible = true, updated_at = now() WHERE content_id = $1`,
					it.ContentID, hash, state)
				it.CreatedAt = ex.createdAt
				st.Edited++
			default:
				b.Queue(`INSERT INTO analysis.content_items (created_at, content_id, platform, kind, source_id, source_name,
					thread_id, parent_id, author_key, author_is_source, text, lang_hint, hashtags, media_ids, status, skip_reason,
					first_seen_at, last_seen_at, tag_spans, content_version, depth, author_id, captions, captions_lang, captions_source,
					read_reason)
					VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,'visible',$15,$16,$16,$17,$18,$19,$20,$21,$22,$23,$24)
					ON CONFLICT (created_at, content_id) DO NOTHING`,
					it.CreatedAt, it.ContentID, it.Platform, it.Kind, it.SourceID, nilIfEmpty(it.SourceName),
					nilIfEmpty(it.ThreadID), nilIfEmpty(it.ParentID), nilIfEmptyBytes(it.AuthorKey), it.AuthorIsSource,
					nilIfEmpty(it.Text), nilIfEmpty(it.LangHint), it.Hashtags, it.MediaIDs, skip, now, textnorm.SpansToInts(it.RemoveSpans),
					it.Version, it.Depth, nilIfEmpty(it.AuthorID), nilIfEmpty(it.Captions), nilIfEmpty(it.CaptionsLang),
					nilIfEmpty(it.CaptionsSource), nilIfEmpty(read))
				if it.ReadAs != "" || read != "" && it.Kind != core.KindPost { // it may have been held before
					b.Queue(`UPDATE analysis.comment_holds SET read_at = now() WHERE content_id = $1 AND read_at IS NULL`, it.ContentID)
				}
				b.Queue(`INSERT INTO analysis.content_index (content_id, created_at, text_hash, state) VALUES ($1,$2,$3,$4)
					ON CONFLICT (content_id) DO NOTHING`, it.ContentID, it.CreatedAt, hash, state)
				st.New++
				if it.Kind != core.KindPost && slices.Contains(s.ChosenPictures, it.Platform) {
					chosen = append(chosen, it.ContentID)
				}
			}
			s.queueMediaWait(b, it, pl, analyzable, seen)
			if !analyzable {
				st.Skipped++
				continue
			}
			p := pl
			reason := "new"
			priority := `$6`
			if seen {
				reason = "edit"
			}
			if seen && it.Kind == core.KindPost {
				// Its text's length picks a post's route. A video that came
				// with its title alone waits on the comments' route; with its
				// description it goes to the posts'. It leaves the first, in
				// the same place, or it would be read and paid for on both.
				priority = `LEAST($6, (SELECT min(o.priority) FROM analysis.analysis_queue o WHERE o.content_id = $1 AND o.route = ANY(` + postRoutes + `)))`
			}
			from, wait := `now()`, s.waitForCompany(it, p, read)
			switch {
			case s.waitsForMedia(it, p):
				from = `GREATEST(now(), ` + mediaUntilSQL + `)` // NULL counts for nothing
			case !seen && it.TitleOnly && waitsInBatch(it, p):
				wait = s.TitleWait // the description comes as an edit, which ends it
			}
			b.Queue(`INSERT INTO analysis.analysis_queue (content_id, route, created_at, thread_id, source_id, lane, priority, reason, old_order, not_before)
				VALUES ($1,$2,$3,$4,$8,$5,`+priority+`,$7,$9,`+from+` + make_interval(secs => $10))
				ON CONFLICT (content_id, route) DO UPDATE SET lane = EXCLUDED.lane,
					priority = LEAST(analysis.analysis_queue.priority, EXCLUDED.priority), reason = EXCLUDED.reason,
					not_before = `+from+`, lease_until = NULL, request_id = NULL, attempts = 0, enqueued_at = now(),
					source_id = EXCLUDED.source_id, old_order = EXCLUDED.old_order`,
				it.ContentID, p.Route, it.CreatedAt, nilIfEmpty(it.ThreadID), p.Lane, p.Priority, reason, QueueSource(*it, p.Route),
				cmp.Or(p.Place, core.OldOrder(it.ContentID, share)), wait.Seconds())
			if seen && it.Kind == core.KindPost {
				b.Queue(`DELETE FROM analysis.analysis_queue WHERE content_id = $1 AND route <> $2 AND route = ANY(`+postRoutes+`)`, it.ContentID, p.Route)
			}
		}
		accountIDs := make([]string, 0, len(accounts))
		for id := range accounts {
			accountIDs = append(accountIDs, id)
		}
		// In ID order, so two batches naming the same accounts lock them in
		// the same order.
		sort.Strings(accountIDs)
		for _, id := range accountIDs {
			a := accounts[id]
			// A new account, or a changed handle, name or link; unchanged
			// ones write nothing.
			b.Queue(`INSERT INTO analysis.accounts (account_id, platform, handle, display_name, url) VALUES ($1, $2, $3, $4, $5)
				ON CONFLICT (account_id) DO UPDATE SET handle = coalesce(EXCLUDED.handle, analysis.accounts.handle),
					display_name = coalesce(EXCLUDED.display_name, analysis.accounts.display_name),
					url = coalesce(EXCLUDED.url, analysis.accounts.url), updated_at = now()
				WHERE EXCLUDED.handle IS DISTINCT FROM analysis.accounts.handle AND EXCLUDED.handle IS NOT NULL
				   OR EXCLUDED.display_name IS DISTINCT FROM analysis.accounts.display_name AND EXCLUDED.display_name IS NOT NULL
				   OR EXCLUDED.url IS DISTINCT FROM analysis.accounts.url AND EXCLUDED.url IS NOT NULL`,
				a.ID, a.Platform, nilIfEmpty(a.Handle), nilIfEmpty(a.DisplayName), nilIfEmpty(a.URL))
		}
		queueLocationNames(b, names)
		if b.Len() > 0 {
			if err := tx.SendBatch(ctx, b).Close(); err != nil {
				return err
			}
		}
		if len(edges) > 0 {
			n, filled, err := insertAudienceEdges(ctx, tx, edges)
			if err != nil {
				return fmt.Errorf("comment network: %w", err)
			}
			st.Audience.Counted, st.Audience.Repeated, st.Audience.Filled = n, len(edges)-n, filled
			if s.DialectLabel != nil {
				st.Labels = map[int16]int{}
				for _, e := range edges {
					st.Labels[e.lang]++
				}
			}
		}
		for _, it := range adopt {
			published, err := s.publishCurrent(ctx, tx, it)
			if err != nil {
				return err
			}
			if published {
				st.Adopted++
				continue
			}
			// No current analysis after all: analysed as an edit.
			p := plan(it)
			if _, err := tx.Exec(ctx, `INSERT INTO analysis.analysis_queue (content_id, route, created_at, thread_id, source_id, lane, priority, reason, old_order)
				VALUES ($1,$2,$3,$4,$7,$5,$6,'edit',$8) ON CONFLICT (content_id, route) DO UPDATE SET not_before = now(), lease_until = NULL,
					request_id = NULL, attempts = 0, enqueued_at = now(), reason = 'edit', source_id = EXCLUDED.source_id,
					old_order = EXCLUDED.old_order`,
				it.ContentID, p.Route, it.CreatedAt, nilIfEmpty(it.ThreadID), p.Lane, p.Priority, QueueSource(*it, p.Route),
				core.OldOrder(it.ContentID, share)); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE analysis.content_index SET state = 'queued' WHERE content_id = $1`, it.ContentID); err != nil {
				return err
			}
			st.Edited++
		}
		if _, err := s.republishItems(ctx, tx, moved); err != nil {
			return err
		}
		// The day's counters last: every batch of a platform adds to the same
		// few rows, and whoever holds them keeps the others waiting until it
		// has committed (analysis.ingest.comment_workers). In one order, or two
		// batches of several platforms would wait for each other.
		last := &pgx.Batch{}
		for _, k := range slices.SortedFunc(maps.Keys(counts), func(a, b dayPlatform) int {
			return cmp.Or(cmp.Compare(a.day, b.day), cmp.Compare(a.platform, b.platform))
		}) {
			c := counts[k]
			last.Queue(`INSERT INTO analysis.comment_sample_daily (day, platform, received, sampled, urgent, share,
				read_brand, read_hot, read_top, read_sample, held)
				VALUES ($1::date, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
				ON CONFLICT (day, platform) DO UPDATE SET received = analysis.comment_sample_daily.received + EXCLUDED.received,
					sampled = analysis.comment_sample_daily.sampled + EXCLUDED.sampled,
					urgent = analysis.comment_sample_daily.urgent + EXCLUDED.urgent, share = EXCLUDED.share,
					read_brand = analysis.comment_sample_daily.read_brand + EXCLUDED.read_brand,
					read_hot = analysis.comment_sample_daily.read_hot + EXCLUDED.read_hot,
					read_top = analysis.comment_sample_daily.read_top + EXCLUDED.read_top,
					read_sample = analysis.comment_sample_daily.read_sample + EXCLUDED.read_sample,
					held = analysis.comment_sample_daily.held + EXCLUDED.held`,
				k.day, k.platform, c.received, c.sampled, c.urgent, share, c.brand, c.hot, c.top, c.sample, c.held)
		}
		queueNameCounts(last, byNames.day, &byNames.counts)
		st.Names, st.NamesNew, st.NamesHeld = byNames.counts.NameTotals, byNames.counts.ReadNew, byNames.counts.ReadHeld
		if last.Len() == 0 {
			return nil
		}
		return tx.SendBatch(ctx, last).Close()
	})
	if err == nil && len(chosen) > 0 {
		// A failure only delays those that wait: they look again on their own.
		if _, werr := s.wakeChosen(ctx, chosen); werr != nil {
			slog.Warn("analysis: pictures of comments chosen for reading not woken", "err", werr)
		}
	}
	return st, err
}

// latest keeps the most recently observed record per content id.
func latest(items []*core.Item) []*core.Item {
	idx := map[string]int{}
	out := make([]*core.Item, 0, len(items))
	for _, it := range items {
		if it == nil || it.ContentID == "" || it.CreatedAt.IsZero() {
			continue
		}
		if i, ok := idx[it.ContentID]; ok {
			if !it.ObservedAt.Before(out[i].ObservedAt) {
				out[i] = it
			}
			continue
		}
		idx[it.ContentID] = len(out)
		out = append(out, it)
	}
	return out
}

func erasedSubjects(ctx context.Context, tx pgx.Tx, items []*core.Item) (map[string]bool, error) {
	var keys, sources []string
	for _, it := range items {
		if len(it.AuthorKey) > 0 {
			keys = append(keys, hex.EncodeToString(it.AuthorKey))
		}
		sources = append(sources, it.SourceID)
		// The accounts it names, so an erased one isn't named again.
		for _, a := range it.Accounts {
			keys = append(keys, hex.EncodeToString([]byte(a.ID)))
			sources = append(sources, a.ID)
		}
	}
	rows, err := tx.Query(ctx, `SELECT subject_type, subject_key FROM analysis.erased_subjects
		WHERE (subject_type = 'author' AND subject_key = ANY($1)) OR (subject_type = 'source' AND subject_key = ANY($2))`, keys, sources)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var t, k string
		if err := rows.Scan(&t, &k); err != nil {
			return nil, err
		}
		out[t+":"+k] = true
	}
	return out, rows.Err()
}

type itemKey struct {
	createdAt time.Time
	contentID string
}

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nilIfEmptyBytes(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	return b
}

// firstOf is the first non-empty string.
func firstOf(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}
