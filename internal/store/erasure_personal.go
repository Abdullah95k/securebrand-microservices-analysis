package store

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// Erasure of personal data (lifecycle.erasure.v1, contracts v1.8.0, the
// owner's D-098: "Yes but not delete the posts and their data just delete
// the personal information"). For an account, what describes it goes: its
// names and profile, its profile pictures and banners with their analysis
// and faces, its author flags, and discovery's candidates and scores. Its
// posts, comments and media stay, with their analysis and text as written,
// under the replacement ID the sender chose; content it publishes later is
// stored under that ID too (the suppression list, by a keyed hash). For a
// person known by their face, their person record and faces go; the media
// stays. Applying is idempotent: after a restore, the same records erase
// the same data again. Subject IDs are never logged.

// ErrNoErasureKey: no erasure is applied without analysis.erasure.hash_key,
// which keys the suppression list (owner D-098: record works without it).
var ErrNoErasureKey = errors.New("erasure: analysis.erasure.hash_key is not set")

// SubjectHash is the keyed hash of an erased subject's ID (HMAC-SHA256 with
// analysis.erasure.hash_key): the only trace of the subject kept once its
// erasure is applied.
func (s *Store) SubjectHash(id string) []byte {
	m := hmac.New(sha256.New, s.ErasureKey)
	m.Write([]byte(id))
	return m.Sum(nil)
}

// suppressions maps the IDs given that belong to erased accounts to their
// replacement. It takes the erasure lock shared, within tx, so a write that
// checks it either finishes before an erasure records its subject (and is
// rewritten by that erasure) or sees it. Without a hash key nothing can have
// been erased, and nothing is looked up.
func (s *Store) suppressions(ctx context.Context, tx pgx.Tx, ids []string) (map[string]string, error) {
	if len(s.ErasureKey) == 0 {
		return nil, nil
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext('analysis.erasure'))`); err != nil {
		return nil, err
	}
	var some bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.erasure_suppressions)`).Scan(&some); err != nil || !some {
		return nil, err
	}
	byHash := map[string]string{}
	hashes := make([][]byte, 0, len(ids))
	for _, id := range ids {
		if id == "" || core.IsReplacementID(id) {
			continue
		}
		h := s.SubjectHash(id)
		if _, seen := byHash[string(h)]; !seen {
			byHash[string(h)] = id
			hashes = append(hashes, h)
		}
	}
	if len(hashes) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `SELECT subject_hash, replacement_id FROM analysis.erasure_suppressions WHERE subject_hash = ANY($1)`, hashes)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var h []byte
		var rep string
		if err := rows.Scan(&h, &rep); err != nil {
			return nil, err
		}
		out[byHash[string(h)]] = rep
	}
	return out, rows.Err()
}

// countReplaced reports n records of kind that named an erased account.
func (s *Store) countReplaced(kind string, n int) {
	if s.Replaced != nil && n > 0 {
		s.Replaced(kind, n)
	}
}

// suppressItems puts the replacement of each erased account an item names
// in its place, also where a post filed under the account's number does
// (core.AccountPost), and returns how many items changed. gone are the
// items that are such a post themselves: they aren't stored.
func (s *Store) suppressItems(ctx context.Context, tx pgx.Tx, items []*core.Item) (n int, gone map[string]bool, err error) {
	if len(s.ErasureKey) == 0 || len(items) == 0 {
		return 0, nil, nil
	}
	var ids []string
	for _, it := range items {
		ids = append(append(ids, it.AccountIDs()...), core.PostAccount(it.ContentID), core.PostAccount(it.ThreadID))
		for _, a := range it.Accounts {
			ids = append(ids, handleKey(a))
		}
	}
	sup, err := s.suppressions(ctx, tx, ids)
	if err != nil || len(sup) == 0 {
		return 0, nil, err
	}
	if err := s.suppressPeople(ctx, tx, items, sup); err != nil {
		return 0, nil, err
	}
	gone = map[string]bool{}
	for _, it := range items {
		if _, ok := sup[core.PostAccount(it.ContentID)]; ok {
			gone[it.ContentID] = true
			continue
		}
		changed := false
		if rep, ok := sup[core.PostAccount(it.ThreadID)]; ok {
			changed = it.ReplacePost(it.ThreadID, core.ErasedPost(rep))
		}
		for _, id := range it.AccountIDs() {
			if rep, ok := sup[id]; ok && it.ReplaceAccount(id, rep) {
				changed = true
			}
		}
		if changed {
			n++
		}
	}
	return n, gone, nil
}

// ErasePersonal handles a lifecycle.erasure.v1 request as
// analysis.erasure.mode says: "record" (the default) keeps it, waiting,
// and changes nothing; "apply" applies it (only with
// analysis.erasure.hash_key; without it, it waits); "off" ignores it.
// consumer names this service in the acknowledgements of the files it
// drops.
func (s *Store) ErasePersonal(ctx context.Context, e core.PersonalErasure, consumer string) (map[string]int64, error) {
	switch {
	case s.ErasureMode == config.ErasureApply && len(s.ErasureKey) > 0:
		return s.applyPersonal(ctx, e, consumer)
	case s.ErasureMode == config.ErasureOff:
		return map[string]int64{"ignored": 1}, nil
	default:
		// Record mode, or apply mode without the hash key: it waits, and
		// is applied once both are there.
		// A request refused before and sent again, corrected, takes the
		// refused one's place. So does one sent again as a new record
		// (another event ID): it can bring more IDs of the person, so it
		// is applied again.
		err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO analysis.erasures (request_id, subject, subject_key, mode, stats, event_id, platform,
					replacement_id, order_ref, received_at)
				VALUES ($1, $2, $3, 'record', '{"recorded": 1}', $4, $5, $6, $7, now())
				ON CONFLICT (request_id) DO UPDATE SET subject = EXCLUDED.subject, subject_key = EXCLUDED.subject_key, mode = 'record',
					stats = EXCLUDED.stats, event_id = EXCLUDED.event_id, platform = EXCLUDED.platform,
					replacement_id = EXCLUDED.replacement_id, order_ref = EXCLUDED.order_ref, received_at = now(),
					done_at = NULL, refusal = NULL
				WHERE analysis.erasures.refusal IS NOT NULL OR analysis.erasures.event_id IS DISTINCT FROM EXCLUDED.event_id`,
				e.RequestID, e.Subject, e.SubjectID, e.EventID, e.Platform, nilIfEmpty(e.ReplacementID), e.OrderRef); err != nil {
				return err
			}
			return keepOtherIDs(ctx, tx, e)
		})
		return map[string]int64{"recorded": 1}, err
	}
}

// pendingErasure is an erasure e that waits to be applied: a request record
// mode kept, or one applied that found another ID of its person since.
const pendingErasure = `(e.done_at IS NULL AND e.subject IN ('account', 'person') AND e.subject_key IS NOT NULL
	OR e.subject = 'account' AND e.refusal IS NULL AND EXISTS (SELECT 1 FROM analysis.erasure_ids i WHERE i.request_id = e.request_id))`

// PendingErasures counts the lifecycle requests not applied yet, or not to
// every ID known of their person, and the replacement IDs content came back
// under whose request hasn't been read.
func (s *Store) PendingErasures(ctx context.Context) (int, error) {
	var n int
	err := s.DB.QueryRow(ctx, `SELECT (SELECT count(*) FROM analysis.erasures e WHERE `+pendingErasure+`)
		+ (SELECT count(DISTINCT replacement_id) FROM analysis.erasure_ids WHERE request_id = '')`).Scan(&n)
	return n, err
}

// ApplyPendingErasures applies up to limit requests that wait
// (pendingErasure), oldest first, once analysis.erasure.mode is "apply". Without
// analysis.erasure.hash_key they wait. It returns how many were applied; one
// refused isn't counted, and doesn't hold back the next.
func (s *Store) ApplyPendingErasures(ctx context.Context, limit int, consumer string) (int, error) {
	if len(s.ErasureKey) == 0 {
		return 0, nil
	}
	rows, err := s.DB.Query(ctx, `SELECT request_id, coalesce(event_id, ''), subject, coalesce(platform, ''), coalesce(subject_key, ''),
			coalesce(replacement_id, ''), coalesce(order_ref, ''), coalesce(subject_handle_sha256, '')
		FROM analysis.erasures e WHERE `+pendingErasure+` ORDER BY received_at LIMIT $1`, limit)
	if err != nil {
		return 0, err
	}
	pending, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (core.PersonalErasure, error) {
		var e core.PersonalErasure
		err := r.Scan(&e.RequestID, &e.EventID, &e.Subject, &e.Platform, &e.SubjectID, &e.ReplacementID, &e.OrderRef, &e.SubjectHandleHash)
		return e, err
	})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range pending {
		stats, err := s.applyPersonal(ctx, e, consumer)
		if err != nil {
			return n, fmt.Errorf("erasure %s: %w", e.RequestID, err)
		}
		if stats["refused"] == 0 {
			n++
		}
	}
	return n, nil
}

// ApplyErasureRequest applies one request that record mode kept, by its
// request ID: the owner's explicit order, whatever the mode.
func (s *Store) ApplyErasureRequest(ctx context.Context, requestID, consumer string) (map[string]int64, error) {
	var e core.PersonalErasure
	var refusal string
	err := s.DB.QueryRow(ctx, `SELECT request_id, coalesce(event_id, ''), subject, coalesce(platform, ''), coalesce(subject_key, ''),
			coalesce(replacement_id, ''), coalesce(order_ref, ''), coalesce(subject_handle_sha256, ''), coalesce(refusal, '')
		FROM analysis.erasures WHERE request_id = $1 AND subject IN ('account', 'person')`, requestID).
		Scan(&e.RequestID, &e.EventID, &e.Subject, &e.Platform, &e.SubjectID, &e.ReplacementID, &e.OrderRef, &e.SubjectHandleHash, &refusal)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("no personal-data erasure request %q", requestID)
	}
	if err != nil {
		return nil, err
	}
	if refusal != "" {
		return nil, fmt.Errorf("erasure %s was refused (%s): it has to be sent again, corrected", e.RequestID, refusal)
	}
	if e.SubjectID == "" {
		var more bool // other IDs of the person found since
		if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.erasure_ids WHERE request_id = $1)`, e.RequestID).Scan(&more); err != nil {
			return nil, err
		}
		if !more {
			return map[string]int64{"already_done": 1}, nil
		}
	}
	return s.applyPersonal(ctx, e, consumer)
}

// applyPersonal applies one request (applyAccount for an account).
func (s *Store) applyPersonal(ctx context.Context, e core.PersonalErasure, consumer string) (map[string]int64, error) {
	if len(s.ErasureKey) == 0 {
		return nil, ErrNoErasureKey
	}
	var stats map[string]int64
	switch e.Subject {
	case core.ErasureAccount:
		return s.applyAccount(ctx, e, consumer)
	case core.ErasurePerson:
		n, err := strconv.ParseInt(strings.TrimPrefix(e.SubjectID, "person:"), 10, 64)
		if err != nil || !strings.HasPrefix(e.SubjectID, "person:") || n <= 0 {
			return nil, fmt.Errorf("erasure %s: a person subject is person:<n>", e.RequestID)
		}
		err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
			if err := holdPublishers(ctx, tx); err != nil {
				return err
			}
			var err error
			if stats, err = erasePerson(ctx, tx, n); err != nil {
				return err
			}
			if err := upsertErasure(ctx, tx, e, s.SubjectHash(e.SubjectID), stats); err != nil {
				return err
			}
			return s.recordWaits(ctx, tx, e.RequestID, []string{e.SubjectID})
		})
		return stats, err
	}
	return nil, fmt.Errorf("erasure %s: unknown subject %q", e.RequestID, e.Subject)
}

// upsertErasure records a request as applied (stats set) or being applied
// (stats nil: the subject stays, and the request waits, until its data is
// erased). Applied, it is answered again (AnswerErasures); something found by
// an earlier pass still counts as found.
func upsertErasure(ctx context.Context, tx pgx.Tx, e core.PersonalErasure, hash []byte, stats map[string]int64) error {
	var sb []byte
	var done *time.Time
	found := false
	subject, handle := &e.SubjectID, nilIfEmpty(e.SubjectHandleHash)
	if stats != nil {
		var err error
		if sb, err = json.Marshal(stats); err != nil {
			return err
		}
		now := time.Now()
		done, subject, handle = &now, nil, nil
		for _, n := range stats {
			found = found || n > 0
		}
	}
	_, err := tx.Exec(ctx, `INSERT INTO analysis.erasures (request_id, subject, subject_key, mode, stats, event_id, platform,
			replacement_id, order_ref, subject_hash, done_at, received_at, applied_at, found, subject_handle_sha256)
		VALUES ($1, $2, $3, 'apply', coalesce($4, '{}'::jsonb), $5, $6, $7, $8, $9, $10, now(),
			CASE WHEN $10::timestamptz IS NOT NULL THEN now() END, $11, $12)
		ON CONFLICT (request_id) DO UPDATE SET subject = EXCLUDED.subject, subject_key = EXCLUDED.subject_key,
			subject_handle_sha256 = EXCLUDED.subject_handle_sha256, mode = 'apply', event_id = coalesce(EXCLUDED.event_id, analysis.erasures.event_id),
			stats = coalesce($4, analysis.erasures.stats), platform = EXCLUDED.platform, replacement_id = EXCLUDED.replacement_id,
			subject_hash = EXCLUDED.subject_hash, done_at = EXCLUDED.done_at, applied_at = EXCLUDED.applied_at,
			found = analysis.erasures.found OR EXCLUDED.found, refusal = NULL, outbox_mark = NULL, answered_at = NULL`,
		e.RequestID, e.Subject, subject, sb, nilIfEmpty(e.EventID), nilIfEmpty(e.Platform), nilIfEmpty(e.ReplacementID),
		nilIfEmpty(e.OrderRef), hash, done, found, handle)
	return err
}

// eraseAccount deletes what describes the account id and puts rep in its
// place in the content kept, except in the held comments (replaceHolds).
// Running it again changes nothing.
func (s *Store) eraseAccount(ctx context.Context, tx pgx.Tx, id, rep, consumer string) (map[string]int64, error) {
	stats := map[string]int64{}
	key, rkey := []byte(id), []byte(rep)
	exec := func(name, q string, args ...any) error {
		tag, err := tx.Exec(ctx, q, args...)
		if err != nil {
			return fmt.Errorf("erase %s: %w", name, err)
		}
		if name != "" {
			stats[name] += tag.RowsAffected()
		}
		return nil
	}
	person, err := storedPerson(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	// What describes the account: its names and profile, its author flags
	// and the team's overrides of them, a person's link to it and the
	// suggestions seeded from it.
	forms := core.AccountForms(id)
	for _, q := range []struct {
		name, sql string
		arg       any
	}{
		{"accounts", `DELETE FROM analysis.accounts WHERE account_id = $1`, id},
		{"author_flags", `DELETE FROM analysis.authors WHERE author_key = $1`, key},
		{"author_overrides", `DELETE FROM analysis.author_overrides WHERE author_key = $1`, key},
		{"person_links", `UPDATE analysis.persons SET account_id = NULL, updated_at = now() WHERE account_id = ANY($1)`, forms},
		{"", `DELETE FROM analysis.face_proposals WHERE account_id = ANY($1)`, forms},
	} {
		if err := exec(q.name, q.sql, q.arg); err != nil {
			return nil, err
		}
	}
	for _, form := range forms {
		if err := scrubFaceActionAccount(ctx, tx, form); err != nil {
			return nil, fmt.Errorf("erase face actions: %w", err)
		}
	}
	n, err := eraseCandidates(ctx, tx, id, "")
	if err != nil {
		return nil, err
	}
	stats["candidates"] = n
	// Where it is from (D-101): its observations and location go, and a
	// tombstone follows if a record went out. Who it commented on and who
	// commented on it (D-101 L5a): its rows and number go. Both are kept
	// under the handle for a Facebook account that is a code.
	for _, kept := range slices.Compact([]string{id, person}) {
		if kept == "" {
			continue
		}
		if n, err = eraseLocation(ctx, tx, kept); err != nil {
			return nil, err
		}
		stats["locations"] += n
		if n, err = eraseAudience(ctx, tx, kept); err != nil {
			return nil, err
		}
		stats["comment_network"] += n
	}
	// Its audience mix (D-101 L5b): withdrawn at once if one went out.
	withdrawn, err := eraseAudienceMix(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if withdrawn {
		stats["audience_mix"] = 1
	}
	// What fbs announced itself is filed under its own form of the ID.
	if err := adoptFBFiles(ctx, tx, id); err != nil {
		return nil, err
	}
	// Its profile pictures and banners, and the covers of the sounds it made
	// (core.MediaJob.Describes): the files' jobs (pending ones are
	// acknowledged, so the collector deletes them), their analysis and
	// their faces. Only these media are owned by an account or a sound (a
	// content file's owner is its item), so their analysis and faces are
	// found even without the job.
	rows, err := tx.Query(ctx, `SELECT media_id FROM analysis.media_jobs
			WHERE owner_content_id = $1 AND role IN ('profile_picture', 'banner')
				OR source_id = $1 AND kind = 'image' AND owner_content_id LIKE '%:audio:%'
		UNION SELECT media_id FROM analysis.media_analyses WHERE owner_content_id = $1
				OR source_id = $1 AND kind = 'image' AND owner_content_id LIKE '%:audio:%'
		UNION SELECT media_id FROM analysis.face_media WHERE owner_content_id = $1
				OR source_id = $1 AND kind = 'image' AND owner_content_id LIKE '%:audio:%'`, id)
	if err != nil {
		return nil, err
	}
	pics, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	if err := s.erasePictures(ctx, tx, pics, consumer, stats); err != nil {
		return nil, err
	}
	// What was filed as a post under its number goes; the comments on it
	// and its files move off that ID.
	var filed accountPost
	if post := core.AccountPost(id); post != "" {
		if filed, err = eraseAccountPost(ctx, tx, post, core.ErasedPost(rep), stats); err != nil {
			return nil, err
		}
	}
	// The content stays, under rep. The items first: their keys find their
	// analyses (every version) and their rollup days.
	rows, err = tx.Query(ctx, `UPDATE analysis.content_items SET
			source_id = CASE WHEN source_id = $1 THEN $3 ELSE source_id END,
			source_name = CASE WHEN source_id = $1 THEN NULL ELSE source_name END,
			author_id = CASE WHEN author_id = $1 THEN $3 ELSE author_id END,
			author_key = CASE WHEN author_key = $2 THEN $4 ELSE author_key END
		WHERE source_id = $1 OR author_key = $2 RETURNING created_at, content_id`, id, key, rep, rkey)
	if err != nil {
		return nil, fmt.Errorf("erase items: %w", err)
	}
	var keys []itemKey
	for rows.Next() {
		var k itemKey
		if err := rows.Scan(&k.createdAt, &k.contentID); err != nil {
			rows.Close()
			return nil, err
		}
		keys = append(keys, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	stats["items"] = int64(len(keys))
	// The IDs its items had before migration 00061 (the items hold rep now).
	if err := exec("", `DELETE FROM analysis.replaced_writers r WHERE r.author_id = $1 OR r.author_key = $2
		OR EXISTS (SELECT 1 FROM analysis.content_items c WHERE c.created_at = r.created_at AND c.content_id = r.content_id AND c.author_key = $3)`,
		id, key, rkey); err != nil {
		return nil, err
	}
	// The comments moved off its post are published again too, each once.
	own := make(map[string]bool, len(keys))
	for _, k := range keys {
		own[k.contentID] = true
	}
	for _, k := range filed.comments {
		if !own[k.contentID] {
			keys = append(keys, k)
		}
	}
	ats := make([]time.Time, len(keys))
	ids := make([]string, len(keys))
	days := map[time.Time]bool{}
	for _, at := range filed.days {
		days[s.Day(at)] = true
	}
	for i, k := range keys {
		ats[i], ids[i] = k.createdAt, k.contentID
		days[s.Day(k.createdAt)] = true
	}
	if len(keys) > 0 {
		if err := exec("analyses", `UPDATE analysis.analyses t SET
				source_id = CASE WHEN t.source_id = $3 THEN $5 ELSE t.source_id END,
				author_key = CASE WHEN t.author_key = $4 THEN $6 ELSE t.author_key END
			FROM unnest($1::timestamptz[], $2::text[]) AS k(created_at, content_id)
			WHERE t.created_at = k.created_at AND t.content_id = k.content_id AND (t.source_id = $3 OR t.author_key = $4)`,
			ats, ids, id, key, rep, rkey); err != nil {
			return nil, err
		}
		var hasEmbeddings bool
		if err := tx.QueryRow(ctx, `SELECT to_regclass('analysis.embeddings') IS NOT NULL`).Scan(&hasEmbeddings); err != nil {
			return nil, err
		}
		if hasEmbeddings {
			if err := exec("embeddings", `UPDATE analysis.embeddings SET source_id = $3 WHERE content_id = ANY($1) AND source_id = $2`,
				ids, id, rep); err != nil {
				return nil, err
			}
		}
	}
	if err := exec("mentions", `UPDATE analysis.entity_mentions SET author_key = $2 WHERE author_key = $1`, key, rkey); err != nil {
		return nil, err
	}
	// The media analyses of its files, kept to be published again.
	rows, err = tx.Query(ctx, `UPDATE analysis.media_analyses SET source_id = $2 WHERE source_id = $1 RETURNING media_id`, id, rep)
	if err != nil {
		return nil, fmt.Errorf("erase media_analyses: %w", err)
	}
	media, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("erase media_analyses: %w", err)
	}
	stats["media_analyses"] += int64(len(media))
	media = append(media, filed.media...)
	for _, q := range []struct{ name, sql string }{
		{"mentions", `UPDATE analysis.entity_mentions SET source_id = $2 WHERE source_id = $1`},
		{"", `UPDATE analysis.analysis_queue SET source_id = $2 WHERE source_id = $1`},
		{"media", `UPDATE analysis.media_jobs SET source_id = $2 WHERE source_id = $1`},
		{"media", `UPDATE analysis.media_jobs SET owner_content_id = $2 WHERE owner_content_id = $1`},
		{"media_analyses", `UPDATE analysis.media_analyses SET owner_content_id = $2 WHERE owner_content_id = $1`},
		{"face_links", `UPDATE analysis.face_media SET source_id = $2 WHERE source_id = $1`},
		{"face_links", `UPDATE analysis.face_media SET owner_content_id = $2 WHERE owner_content_id = $1`},
		// The set read in full: its posts stay in it under the replacement,
		// the account itself leaves it (below).
		{"", `UPDATE analysis.full_read_set SET source_id = $2 WHERE source_id = $1 AND kind = 'post'`},
		{"", `UPDATE analysis.full_read_waiting SET source_id = $2 WHERE source_id = $1`},
		// Our team's sources keep the account under its replacement; a
		// portal organisation's never count an erased account (contracts
		// v1.13.0): erasePortalSource below.
		{"", `INSERT INTO analysis.client_sources (client_id, source_id) SELECT client_id, $2 FROM analysis.client_sources
			WHERE source_id = $1 AND managed_by IS NULL ON CONFLICT DO NOTHING`},
	} {
		if err := exec(q.name, q.sql, id, rep); err != nil {
			return nil, err
		}
	}
	if err := exec("client_sources", `DELETE FROM analysis.client_sources WHERE source_id = $1`, id); err != nil {
		return nil, err
	}
	for _, table := range []string{"full_read_set", "full_read_from"} {
		if err := exec("", `DELETE FROM analysis.`+table+` WHERE key = $1`, id); err != nil {
			return nil, err
		}
	}
	portal, err := s.erasePortalSource(ctx, tx, id, rep)
	if err != nil {
		return nil, err
	}
	if portal > 0 {
		stats["portal_sources"] = portal
	}
	// The rollups of every day the account appears in are worked out
	// again from the rows above, now under rep.
	for d := range days {
		if err := exec("", `INSERT INTO analysis.rollup_dirty (day) VALUES ($1) ON CONFLICT (day) DO UPDATE SET marked_at = now()`, d); err != nil {
			return nil, err
		}
	}
	if err := exec("", `INSERT INTO analysis.rollup_dirty (day)
		SELECT day FROM analysis.rollup_source_daily WHERE source_id = $1
		UNION SELECT day FROM analysis.rollup_topic_daily WHERE source_id = $1
		UNION SELECT day FROM analysis.rollup_entity_daily WHERE source_id = $1
		UNION SELECT day FROM analysis.rollup_flag_daily WHERE source_id = $1
		ON CONFLICT (day) DO UPDATE SET marked_at = now()`, id); err != nil {
		return nil, err
	}
	if err := moveLeft(ctx, tx, "source_id", id, &rep); err != nil {
		return nil, fmt.Errorf("erase: %w", err)
	}
	// E2: its flag waiting to be published goes (analysis.author.v1 isn't
	// compacted: nothing more is sent for it), and the records that named
	// it are published again under rep.
	if err := exec("", `DELETE FROM analysis.outbox WHERE topic = $1 AND key = $2`, topics.AnalysisAuthor, id); err != nil {
		return nil, err
	}
	if stats["republished_results"], err = s.republishItems(ctx, tx, keys); err != nil {
		return nil, err
	}
	// The QR codes in its own pictures (its phone number, a link to its
	// profile), before their analyses are published again.
	if err := exec("qr_codes", `UPDATE analysis.media_analyses m SET result = m.result - 'qr_codes'
		WHERE (m.media_id = ANY($1) OR m.owner_content_id = ANY($2)) AND m.result ? 'qr_codes'
		  AND `+fmt.Sprintf(mediaAuthor, "m.owner_content_id", "m.source_id")+` = $3`, media, ids, rep); err != nil {
		return nil, err
	}
	// And those of its pictures in a batch now, whose results come later.
	if err := exec("", `UPDATE analysis.media_jobs m SET batch_context = m.batch_context - 'codes'
		WHERE m.batch_request IS NOT NULL AND m.batch_context ? 'codes'
		  AND `+fmt.Sprintf(mediaAuthor, "m.owner_content_id", "m.source_id")+` = $1`, rep); err != nil {
		return nil, err
	}
	if stats["republished_media"], err = s.republishMedia(ctx, tx, media, ids); err != nil {
		return nil, err
	}
	return stats, nil
}

// adoptFBFiles files what fbs announced on its own topic (fb.media.ready.v1)
// for the account id, under "fb:page:<n>", under the contract's form of the
// ID, so that the erasure finds it: the pages' and commenters' own pictures,
// the files of the pages' posts and comments, their faces and mentions. The
// days of the mentions are worked out again. Nothing for another platform.
func adoptFBFiles(ctx context.Context, tx pgx.Tx, id string) error {
	forms := core.AccountForms(id)
	if len(forms) < 2 {
		return nil
	}
	for _, q := range []string{
		`INSERT INTO analysis.rollup_dirty (day) SELECT DISTINCT day FROM analysis.entity_mentions
			WHERE source_id = $2 AND $1 <> $2 AND content_id LIKE 'media:%'
			ON CONFLICT (day) DO UPDATE SET marked_at = now()`,
		`UPDATE analysis.entity_mentions SET source_id = $1 WHERE source_id = $2 AND content_id LIKE 'media:%'`,
		`UPDATE analysis.media_jobs SET source_id = $1 WHERE source_id = $2`,
		`UPDATE analysis.media_jobs SET owner_content_id = $1 WHERE owner_content_id = $2`,
		`UPDATE analysis.media_analyses SET source_id = $1 WHERE source_id = $2`,
		`UPDATE analysis.media_analyses SET owner_content_id = $1 WHERE owner_content_id = $2`,
		`UPDATE analysis.face_media SET source_id = $1 WHERE source_id = $2`,
		`UPDATE analysis.face_media SET owner_content_id = $1 WHERE owner_content_id = $2`,
	} {
		if _, err := tx.Exec(ctx, q, forms[0], forms[1]); err != nil {
			return fmt.Errorf("erase fbs's files: %w", err)
		}
	}
	return nil
}

// replaceHolds rewrites the held comments (D-093) that name an account of
// reps, as their source, author or an account they mention: its replacement
// takes its place, and its names go. All of them in one read: no index finds
// the accounts a held comment mentions.
func replaceHolds(ctx context.Context, tx pgx.Tx, reps map[string]string) (int64, error) {
	ids := slices.Sorted(maps.Keys(reps))
	if len(ids) == 0 {
		return 0, nil
	}
	rows, err := tx.Query(ctx, `SELECT content_id, `+heldItem+` FROM analysis.comment_holds h
		WHERE source_id = ANY($1) OR author_key = ANY($2) OR `+holdNames+`
		FOR UPDATE`, ids, bytesOf(ids))
	if err != nil {
		return 0, err
	}
	type hold struct {
		id   string
		item []byte
	}
	holds, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (hold, error) {
		var h hold
		err := r.Scan(&h.id, &h.item)
		return h, err
	})
	if err != nil {
		return 0, err
	}
	for _, h := range holds {
		it, err := readHold(h.item)
		if err != nil {
			return 0, fmt.Errorf("held comment: %w", err)
		}
		for _, id := range append(it.AccountIDs(), string(it.AuthorKey)) {
			if rep, ok := reps[id]; ok {
				it.ReplaceAccount(id, rep)
			}
		}
		rec, err := json.Marshal(it)
		if err != nil {
			return 0, err
		}
		if _, err := tx.Exec(ctx, `UPDATE analysis.comment_holds SET source_id = $2, author_key = $3, item = $4, updated_at = now()
			WHERE content_id = $1`, h.id, it.SourceID, nilIfEmptyBytes(it.AuthorKey), rec); err != nil {
			return 0, err
		}
	}
	return int64(len(holds)), nil
}

// samePerson is a person and everyone merged into them, directly or through
// another (merge_persons): our team decided that they are one, and each
// merged record still holds a name.
func samePerson(ctx context.Context, tx pgx.Tx, person int64) ([]int64, error) {
	rows, err := tx.Query(ctx, `WITH RECURSIVE same AS (
			SELECT $1::bigint AS person_id
			UNION SELECT p.person_id FROM analysis.persons p JOIN same s ON p.merged_into = s.person_id)
		SELECT person_id FROM same ORDER BY person_id`, person)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

// erasePerson deletes a person (person:<n>) known by their face, with
// everyone merged into them (samePerson): their faces, wherever they were
// seen (linked to them, or in a group linked to them and not to somebody
// else), with the crops; the groups' links to them; their proposals; and
// the person records. The media files stay.
func erasePerson(ctx context.Context, tx pgx.Tx, person int64) (map[string]int64, error) {
	stats := map[string]int64{}
	people, err := samePerson(ctx, tx, person)
	if err != nil {
		return nil, err
	}
	// Their numbers are never given again, even to a DEFINE of one of them
	// read after this.
	if _, err := tx.Exec(ctx, `INSERT INTO analysis.person_numbers (person_id, erased_at) SELECT unnest($1::bigint[]), now()
		ON CONFLICT (person_id) DO UPDATE SET erased_at = coalesce(analysis.person_numbers.erased_at, EXCLUDED.erased_at)`, people); err != nil {
		return nil, err
	}
	var hasGroups bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('analysis.face_groups') IS NOT NULL`).Scan(&hasGroups); err != nil {
		return nil, err
	}
	if hasGroups {
		rows, err := tx.Query(ctx, `SELECT face_id, group_id FROM analysis.faces
			WHERE person_id = ANY($1) OR person_id IS NULL
				AND group_id IN (SELECT group_id FROM analysis.face_groups WHERE person_id = ANY($1))`, people)
		if err != nil {
			return nil, err
		}
		var faces []int64
		groupSet := map[int64]bool{}
		for rows.Next() {
			var f int64
			var g *int64
			if err := rows.Scan(&f, &g); err != nil {
				rows.Close()
				return nil, err
			}
			faces = append(faces, f)
			if g != nil {
				groupSet[*g] = true
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO analysis.face_crop_deletes (crop_key)
			SELECT crop_key FROM analysis.faces WHERE face_id = ANY($1) ON CONFLICT (crop_key) DO NOTHING`, faces); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM analysis.face_proposals WHERE face_id = ANY($1)`, faces); err != nil {
			return nil, err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM analysis.faces WHERE face_id = ANY($1)`, faces)
		if err != nil {
			return nil, err
		}
		stats["faces"] = tag.RowsAffected()
		tag, err = tx.Exec(ctx, `UPDATE analysis.face_groups SET person_id = NULL, state = 'open', changed_at = now() WHERE person_id = ANY($1)`, people)
		if err != nil {
			return nil, err
		}
		stats["face_groups"] = tag.RowsAffected()
		groups := make([]int64, 0, len(groupSet))
		for g := range groupSet {
			groups = append(groups, g)
		}
		if err := refreshFaceGroups(ctx, tx, groups); err != nil {
			return nil, err
		}
	}
	// The kept face actions about them lose the name, the account and the
	// notes (F3b).
	for _, id := range people {
		if err := scrubFaceActions(ctx, tx, id); err != nil {
			return nil, err
		}
	}
	// Its proposals go with it (ON DELETE CASCADE).
	tag, err := tx.Exec(ctx, `DELETE FROM analysis.persons WHERE person_id = ANY($1)`, people)
	if err != nil {
		return nil, err
	}
	stats["persons"] = tag.RowsAffected()
	return stats, nil
}
