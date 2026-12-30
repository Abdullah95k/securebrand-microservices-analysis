package store

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// An erasure of a person with several IDs. On Facebook the ID of most
// commenters is a code that is another one a day later (the master, 25 Dec
// 2026), so a request names one ID and may bring the hash of the person's
// handle and other IDs (contracts v1.18.0). Everything known about the
// person is erased, under the one replacement:
//   - the ID the request is about;
//   - the other IDs it brings (SubjectAliases);
//   - every writer of ours with the handle (SubjectHandleHash);
//   - a writer who comes later with the handle, whose content is stored
//     under the replacement at once (suppressPeople);
//   - the other writer of a comment or post that was read once under an ID
//     and once under the replacement, in either order (sameWriters).
//
// The handle is compared with those who wrote a comment or post, never with
// an account collected as a page (asPage): a page can take a name that a
// person had.
//
// The IDs wait in analysis.erasure_ids until they are erased. Of each, and
// of the handle, only the keyed hash stays.

// keepOtherIDs keeps the handle's hash and the other IDs that a request brings
// while it waits (record mode).
func keepOtherIDs(ctx context.Context, tx pgx.Tx, e core.PersonalErasure) error {
	if e.SubjectHandleHash == "" && len(e.SubjectAliases) == 0 {
		return nil
	}
	const waiting = `request_id = $1 AND done_at IS NULL AND refusal IS NULL`
	if _, err := tx.Exec(ctx, `UPDATE analysis.erasures SET subject_handle_sha256 = coalesce($2, subject_handle_sha256) WHERE `+waiting,
		e.RequestID, nilIfEmpty(e.SubjectHandleHash)); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO analysis.erasure_ids (request_id, account_id, replacement_id)
		SELECT DISTINCT $1, x.id, $3 FROM unnest($2::text[]) AS x(id)
		WHERE EXISTS (SELECT 1 FROM analysis.erasures WHERE `+waiting+`) ON CONFLICT DO NOTHING`,
		e.RequestID, e.SubjectAliases, e.ReplacementID)
	return err
}

// maxHandleIDs is the most accounts one person's handle can have: somebody
// with another code every day has fewer in two years. A handle that more
// have is no person's (a word of a link, say).
const maxHandleIDs = 1000

// applyAccount applies an account's erasure to every ID known of its person.
// Their suppression entries are recorded first, alone under the erasure
// lock; then their data is erased and replaced. A failure between the two
// leaves the request waiting, to be applied again. Without a SubjectID the
// request was applied before, and only the IDs found since are erased.
//
// Two requests are refused (stats "refused"), and nothing is erased: one
// whose replacement ID already stands for another subject, and one whose
// handle more accounts have than one person can.
func (s *Store) applyAccount(ctx context.Context, e core.PersonalErasure, consumer string) (map[string]int64, error) {
	first := e.SubjectID != ""
	if first && core.IsReplacementID(e.SubjectID) || !core.IsReplacementID(e.ReplacementID) {
		return nil, fmt.Errorf("erasure %s: an account needs its ID and a replacement ID", e.RequestID)
	}
	var hash []byte
	if first {
		hash = s.SubjectHash(e.SubjectID)
	}
	handle := handleID(e.SubjectHandleHash)
	sent := e.ReplacementID
	lock := func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('analysis.erasure'))`)
		return err
	}
	if first {
		found, err := s.withHandle(ctx, e.SubjectHandleHash)
		if err != nil {
			return nil, err
		}
		refused := ""
		if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
			if err := lock(tx); err != nil {
				return err
			}
			// Two people's content must never run together under one ID.
			var taken bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.erasure_suppressions WHERE replacement_id = $2 AND subject_hash <> $1)
					AND NOT EXISTS (SELECT 1 FROM analysis.erasure_suppressions WHERE subject_hash = $1)`,
				hash, sent).Scan(&taken); err != nil {
				return err
			}
			switch {
			case taken:
				refused = core.ErasureReplacementTaken
			case len(found) > maxHandleIDs:
				refused = core.ErasureInvalid
			}
			if refused != "" {
				return refuseErasure(ctx, tx, e, refused)
			}
			// The first replacement recorded for a subject stays: content
			// already stored under it must keep matching later content.
			if err := tx.QueryRow(ctx, `WITH ins AS (
					INSERT INTO analysis.erasure_suppressions (subject_hash, replacement_id, request_id) VALUES ($1, $2, $3)
					ON CONFLICT (subject_hash) DO NOTHING RETURNING replacement_id)
				SELECT replacement_id FROM ins UNION ALL
				SELECT replacement_id FROM analysis.erasure_suppressions WHERE subject_hash = $1 LIMIT 1`,
				hash, sent, e.RequestID).Scan(&e.ReplacementID); err != nil {
				return err
			}
			if err := upsertErasure(ctx, tx, e, hash, nil); err != nil {
				return err
			}
			if handle == "" {
				return nil
			}
			_, err := tx.Exec(ctx, `INSERT INTO analysis.erasure_suppressions (subject_hash, replacement_id, request_id)
				VALUES ($1, $2, $3) ON CONFLICT (subject_hash) DO NOTHING`, s.SubjectHash(handle), e.ReplacementID, e.RequestID)
			return err
		}); err != nil {
			return nil, err
		}
		if refused != "" {
			return map[string]int64{"refused": 1}, nil
		}
		// Looked up again: from here on, what comes with the handle is
		// stored under the replacement, so these are all of them.
		if found, err = s.withHandle(ctx, e.SubjectHandleHash); err != nil {
			return nil, err
		}
		e.SubjectAliases = slices.Concat(e.SubjectAliases, found)
	}
	var others []string
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		err := lock(tx)
		if err != nil {
			return err
		}
		if others, err = otherIDs(ctx, tx, e, sent); err != nil {
			return err
		}
		hashes := make([][]byte, len(others))
		for i, id := range others {
			hashes[i] = s.SubjectHash(id)
		}
		_, err = tx.Exec(ctx, `INSERT INTO analysis.erasure_suppressions (subject_hash, replacement_id, request_id)
			SELECT h, $2, $3 FROM unnest($1::bytea[]) AS h ON CONFLICT (subject_hash) DO NOTHING`, hashes, e.ReplacementID, e.RequestID)
		return err
	})
	if err != nil {
		return nil, err
	}
	var stats map[string]int64
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		stats = map[string]int64{}
		if err := holdPublishers(ctx, tx); err != nil {
			return err
		}
		held, err := heldIDs(ctx, tx, others)
		if err != nil {
			return err
		}
		var ids []string
		if first {
			ids = append(ids, e.SubjectID)
		}
		for _, id := range others {
			if held[id] {
				ids = append(ids, id)
			}
		}
		// Each under the first replacement recorded for it.
		reps, err := s.suppressions(ctx, tx, ids)
		if err != nil {
			return err
		}
		for _, id := range ids {
			n, err := s.eraseAccount(ctx, tx, id, reps[id], consumer)
			if err != nil {
				return err
			}
			for k, v := range n {
				stats[k] += v
			}
		}
		if stats["held_comments"], err = replaceHolds(ctx, tx, reps); err != nil {
			return err
		}
		if handle != "" {
			if err := eraseHandle(ctx, tx, e.SubjectHandleHash, stats); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM analysis.erasure_ids WHERE request_id = $1 AND account_id = ANY($2)`,
			e.RequestID, append(others, e.SubjectID)); err != nil {
			return err
		}
		stats["other_ids"] = int64(len(ids))
		if first {
			stats["other_ids"]--
			if err := upsertErasure(ctx, tx, e, hash, stats); err != nil {
				return err
			}
		} else if len(ids) > 0 {
			// Answered again (AnswerErasures), with these counts added.
			more, err := json.Marshal(stats)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE analysis.erasures e SET done_at = now(), applied_at = now(), found = true,
					outbox_mark = NULL, answered_at = NULL, stats = coalesce(e.stats, '{}') || (
						SELECT jsonb_object_agg(x.k, x.v::bigint + coalesce((e.stats->>x.k)::bigint, 0)) FROM jsonb_each_text($2) AS x(k, v))
				WHERE request_id = $1`, e.RequestID, more); err != nil {
				return err
			}
		}
		return s.recordWaits(ctx, tx, e.RequestID, ids)
	})
	return stats, err
}

// withHandle are the Facebook accounts that wrote something here and whose
// handle has the hash ("" for none), without those collected as a page, at
// most one more than one person can have. Of one whose comments have left there
// can be a number, a score or a picture. A comment that is only held isn't
// in analysis.accounts, so the held comments are read as well; no index
// finds them, and this isn't done under the erasure lock, which ingestion
// waits for.
func (s *Store) withHandle(ctx context.Context, hash string) ([]string, error) {
	if hash == "" {
		return nil, nil
	}
	rows, err := s.DB.Query(ctx, `SELECT x.id FROM (
			SELECT a.account_id AS id FROM analysis.accounts a WHERE a.platform = 'facebook' AND a.handle IS NOT NULL AND `+handleHash("a.handle")+` = $1
				AND (EXISTS (SELECT 1 FROM analysis.content_items c WHERE c.author_key = convert_to(a.account_id, 'UTF8'))
					OR EXISTS (SELECT 1 FROM analysis.account_numbers n WHERE n.account_id = a.account_id)
					OR EXISTS (SELECT 1 FROM analysis.authors t WHERE t.platform = 'facebook' AND t.author_key = convert_to(a.account_id, 'UTF8'))
					OR EXISTS (SELECT 1 FROM analysis.media_jobs m WHERE m.owner_content_id = a.account_id))
			UNION SELECT a->>'ID' FROM analysis.comment_holds h, `+heldAccounts+` a
				WHERE h.platform = 'facebook' AND a->>'ID' = h.item->>'AuthorID' AND `+handleHash("a->>'Handle'")+` = $1) x
		WHERE x.id LIKE 'fb:account:%' AND position(':account:erased:' IN x.id) = 0 AND NOT `+asPage("x.id")+` LIMIT $2`, hash, maxHandleIDs+1)
	if err != nil {
		return nil, fmt.Errorf("erasure: the accounts with the handle: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("erasure: the accounts with the handle: %w", err)
	}
	return ids, nil
}

// asPage reports, in SQL, whether the Facebook account whose ID is the
// expression id is collected as a page: something here came from it, its own
// record was read (content.account.v1: fbs sends one for a page only), or a
// client lists it.
func asPage(id string) string {
	forms := `(` + id + `, replace(` + id + `, 'fb:account:', 'fb:page:'))`
	return `(EXISTS (SELECT 1 FROM analysis.content_items pc WHERE pc.source_id IN ` + forms + `)
		OR EXISTS (SELECT 1 FROM analysis.comment_holds ph WHERE ph.source_id IN ` + forms + `)
		OR EXISTS (SELECT 1 FROM analysis.accounts pa WHERE pa.account_id = ` + id + ` AND pa.profile_version IS NOT NULL)
		OR EXISTS (SELECT 1 FROM analysis.client_sources pl WHERE pl.source_id IN ` + forms + `)
		OR EXISTS (SELECT 1 FROM analysis.portal_sources po WHERE po.account_id IN ` + forms + `))`
}

// pagesOf are those of ids collected as a page.
func pagesOf(ctx context.Context, tx pgx.Tx, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx, `SELECT x.id FROM (SELECT DISTINCT unnest($1::text[]) AS id) x WHERE `+asPage("x.id"), ids)
	if err != nil {
		return nil, fmt.Errorf("erasure: the pages: %w", err)
	}
	pages, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("erasure: the pages: %w", err)
	}
	for _, id := range pages {
		out[id] = true
	}
	return out, nil
}

// heldAccounts are the accounts a held comment (analysis.comment_holds h)
// names.
const heldAccounts = `jsonb_array_elements(CASE WHEN jsonb_typeof(h.item->'Accounts') = 'array' THEN h.item->'Accounts' ELSE '[]' END)`

// otherIDs are the IDs still to be erased for the request e besides its
// subject's: those it brings or were found for it (SubjectAliases), those
// kept for it, and those that waited for a request with the replacement it
// was sent with. All of them are kept until they are erased.
func otherIDs(ctx context.Context, tx pgx.Tx, e core.PersonalErasure, sent string) ([]string, error) {
	if _, err := tx.Exec(ctx, `WITH early AS (
			DELETE FROM analysis.erasure_ids WHERE request_id = '' AND replacement_id = $5 RETURNING account_id)
		INSERT INTO analysis.erasure_ids (request_id, account_id, replacement_id)
		SELECT $1, x.id, $2 FROM (SELECT unnest($3::text[]) AS id UNION SELECT account_id FROM early) x
		WHERE x.id <> $4 ON CONFLICT DO NOTHING`,
		e.RequestID, e.ReplacementID, e.SubjectAliases, e.SubjectID, sent); err != nil {
		return nil, fmt.Errorf("erasure %s: its other IDs: %w", e.RequestID, err)
	}
	rows, err := tx.Query(ctx, `SELECT account_id FROM analysis.erasure_ids WHERE request_id = $1 AND account_id <> $2 ORDER BY account_id`,
		e.RequestID, e.SubjectID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// eraseHandle deletes what is kept under a Facebook person's handle rather
// than under one of their IDs: the place their name states and their rows in
// the comment network (personOf), discovery's candidates, and the names of an
// account that others only mention.
func eraseHandle(ctx context.Context, tx pgx.Tx, hash string, stats map[string]int64) error {
	key := handleID(hash)
	for _, q := range []struct {
		name  string
		erase func() (int64, error)
	}{
		{"locations", func() (int64, error) { return eraseLocation(ctx, tx, key) }},
		{"comment_network", func() (int64, error) { return eraseAudience(ctx, tx, key) }},
		{"candidates", func() (int64, error) { return eraseCandidates(ctx, tx, "", hash) }},
		{"names", func() (int64, error) {
			tag, err := tx.Exec(ctx, `DELETE FROM analysis.accounts a WHERE a.platform = 'facebook' AND a.handle IS NOT NULL
				AND `+handleHash("a.handle")+` = $1 AND NOT `+asPage("a.account_id"), hash)
			return tag.RowsAffected(), err
		}},
	} {
		n, err := q.erase()
		if err != nil {
			return fmt.Errorf("erase %s: %w", q.name, err)
		}
		stats[q.name] += n
	}
	return nil
}

// suppressPeople adds to sup, the suppressions of the accounts items name and
// of their handles, each writer with an erased person's handle whose ID isn't
// known: it is theirs too. Such an ID is new, so it is kept to be erased
// itself: something of it, a picture say, may have come before its name. An
// account with the handle that an item only mentions loses its names.
func (s *Store) suppressPeople(ctx context.Context, tx pgx.Tx, items []*core.Item, sup map[string]string) error {
	type account struct {
		it      *core.Item
		id, rep string
	}
	var found []account
	var ids []string
	for _, it := range items {
		for _, a := range it.Accounts {
			rep, ok := sup[handleKey(a)]
			if _, known := sup[a.ID]; !ok || known || a.ID == it.SourceID {
				continue
			}
			found, ids = append(found, account{it, a.ID, rep}), append(ids, a.ID)
		}
	}
	pages, err := pagesOf(ctx, tx, ids)
	if err != nil {
		return err
	}
	writers := map[string]string{}
	for _, f := range found {
		switch {
		case pages[f.id]:
		case f.id == f.it.AuthorID:
			sup[f.id], writers[f.id] = f.rep, f.rep
		default:
			f.it.Accounts = slices.DeleteFunc(f.it.Accounts, func(a core.Account) bool { return a.ID == f.id })
		}
	}
	return keepFound(ctx, tx, writers)
}

// keepFound keeps IDs found of erased people, by ID with its replacement, to
// be erased themselves.
func keepFound(ctx context.Context, tx pgx.Tx, found map[string]string) error {
	if len(found) == 0 {
		return nil
	}
	ids := slices.Sorted(maps.Keys(found)) // in one order, so two batches don't lock each other out
	reps := make([]string, len(ids))
	for i, id := range ids {
		reps[i] = found[id]
	}
	if _, err := tx.Exec(ctx, `INSERT INTO analysis.erasure_ids (request_id, account_id, replacement_id)
		SELECT `+requestOf+`, k.id, k.rep FROM unnest($1::text[], $2::text[]) AS k(id, rep) ON CONFLICT DO NOTHING`, ids, reps); err != nil {
		return fmt.Errorf("an erased person's new IDs: %w", err)
	}
	return nil
}

// requestOf is the erasure whose replacement ID is k.rep, "" when none was
// read yet.
const requestOf = `coalesce((SELECT e.request_id FROM analysis.erasures e WHERE e.subject = 'account' AND e.replacement_id = k.rep
	AND e.refusal IS NULL ORDER BY e.received_at LIMIT 1), '')`

// sameWriters keeps an erased writer out of the items read again: a comment
// or post stored under a replacement keeps it, whoever this reading says
// wrote it (contracts v1.18.0). It has one writer, so on Facebook, where
// their ID is another one a day later, the ID this reading names is theirs
// too, and so is the one an item had here that now comes back under a
// replacement (a collector sends the comments again that it read between
// looking the person up and erasing them): both are kept to be erased.
// stored are the items held already, by ID; it returns how many items
// changed.
func sameWriters(ctx context.Context, tx pgx.Tx, items []*core.Item, stored map[string]indexRow) (int, error) {
	var unread, back []string
	for _, it := range items {
		if _, seen := stored[it.ContentID]; !seen && it.Status == core.StatusVisible && it.Kind != core.KindPost && it.AuthorID != "" {
			unread = append(unread, it.ContentID)
			if core.IsReplacementID(it.AuthorID) {
				back = append(back, it.ContentID)
			}
		}
	}
	writer := map[string]string{}
	for id, r := range stored {
		writer[id] = r.author
	}
	if len(unread) > 0 {
		rows, err := tx.Query(ctx, `SELECT content_id, convert_from(author_key, 'UTF8') FROM analysis.comment_holds
			WHERE content_id = ANY($1) AND author_key IS NOT NULL
				AND (position(convert_to(':account:erased:', 'UTF8') IN author_key) > 0 OR content_id = ANY($2))`, unread, back)
		if err != nil {
			return 0, fmt.Errorf("the writers of held comments: %w", err)
		}
		var id, author string
		if _, err := pgx.ForEachRow(rows, []any{&id, &author}, func() error { writer[id] = author; return nil }); err != nil {
			return 0, fmt.Errorf("the writers of held comments: %w", err)
		}
	}
	n := 0
	found := map[string]string{} // an ID, to its replacement
	for _, it := range items {
		was, now := writer[it.ContentID], it.AuthorID
		if it.Status != core.StatusVisible || was == "" || now == "" || was == now {
			continue
		}
		other, rep := now, was
		if core.IsReplacementID(was) {
			it.ReplaceAuthor(was)
			n++
		} else {
			other, rep = was, now
		}
		if core.IsReplacementID(rep) && !core.IsReplacementID(other) && strings.HasPrefix(other, "fb:account:") && other != it.SourceID {
			found[other] = rep
		}
	}
	pages, err := pagesOf(ctx, tx, slices.Collect(maps.Keys(found)))
	if err != nil {
		return 0, err
	}
	for id := range pages {
		delete(found, id)
	}
	return n, keepFound(ctx, tx, found)
}

// holdNames reports whether a held comment (analysis.comment_holds h) names
// one of the accounts $1.
const holdNames = `EXISTS (SELECT 1 FROM ` + heldAccounts + ` a WHERE a->>'ID' = ANY($1))`

// accountColumns are the columns that hold an account's ID and that
// eraseAccount deletes or replaces, by table; those of type bytea hold it as
// bytes. TestAccountColumns keeps the list whole.
var accountColumns = []struct {
	table, column string
	bytes         bool
}{
	{"account_locations", "account_id", false}, {"account_numbers", "account_id", false}, {"accounts", "account_id", false},
	{"analyses", "author_key", true}, {"analysis_queue", "source_id", false}, {"audience_mix_published", "account_id", false},
	{"author_overrides", "author_key", true}, {"authors", "author_key", true}, {"candidates", "account_id", false},
	{"candidates", "resolved_account_id", false}, {"client_sources", "source_id", false}, {"comment_holds", "author_key", true},
	{"comment_holds", "source_id", false}, {"content_items", "author_key", true}, {"content_items", "source_id", false},
	{"entity_mentions", "author_key", true}, {"entity_mentions", "source_id", false}, {"face_media", "owner_content_id", false},
	{"face_media", "source_id", false}, {"face_proposals", "account_id", false}, {"full_read_set", "source_id", false},
	{"full_read_waiting", "source_id", false}, {"location_inputs", "account_id", false},
	{"location_published", "account_id", false}, {"media_analyses", "owner_content_id", false}, {"media_analyses", "source_id", false},
	{"media_jobs", "owner_content_id", false}, {"media_jobs", "source_id", false}, {"persons", "account_id", false},
	{"portal_sources", "account_id", false}, {"replaced_writers", "author_id", false}, {"replaced_writers", "author_key", true},
	{"rollup_entity_daily", "source_id", false}, {"rollup_entity_daily_left", "source_id", false}, {"rollup_flag_daily", "source_id", false},
	{"rollup_flag_daily_left", "source_id", false}, {"rollup_source_daily", "source_id", false}, {"rollup_source_daily_left", "source_id", false},
	{"rollup_topic_daily", "source_id", false}, {"rollup_topic_daily_left", "source_id", false},
}

// heldIDs are those of ids that something here is stored under, found in one
// read of each table: a person has many codes, most of them never seen here,
// and erasing one takes some thirty statements.
func heldIDs(ctx context.Context, tx pgx.Tx, ids []string) (map[string]bool, error) {
	held := map[string]bool{}
	if len(ids) == 0 {
		return held, nil
	}
	of := map[string]string{} // any form of an ID, to the ID
	var forms []string
	for _, id := range ids {
		for _, f := range append(core.AccountForms(id), core.AccountPost(id)) {
			if f != "" {
				of[f], forms = id, append(forms, f)
			}
		}
	}
	parts := []string{
		`SELECT a->>'ID' AS id FROM analysis.comment_holds h, ` + heldAccounts + ` a WHERE a->>'ID' = ANY($1)`,
		`SELECT content_id FROM analysis.content_index WHERE content_id = ANY($1)`,
		`SELECT thread_id FROM analysis.content_items WHERE thread_id = ANY($1)`,
		`SELECT targets->>'account' FROM analysis.face_actions WHERE targets->>'account' = ANY($1)`,
		`SELECT x.a #>> '{}' FROM analysis.face_actions f, jsonb_path_query(f.changes, '$.persons.*[*].a') AS x(a) WHERE x.a #>> '{}' = ANY($1)`,
	}
	for _, c := range accountColumns {
		if c.bytes {
			parts = append(parts, fmt.Sprintf(`SELECT convert_from(%[2]s, 'UTF8') FROM analysis.%[1]s WHERE %[2]s = ANY($2)`, c.table, c.column))
		} else {
			parts = append(parts, fmt.Sprintf(`SELECT %[2]s FROM analysis.%[1]s WHERE %[2]s = ANY($1)`, c.table, c.column))
		}
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT id FROM (`+strings.Join(parts, " UNION ALL ")+`) x`, forms, bytesOf(forms))
	if err != nil {
		return nil, fmt.Errorf("erasure: the IDs held: %w", err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("erasure: the IDs held: %w", err)
	}
	for _, f := range found {
		held[of[f]] = true
	}
	return held, nil
}

func bytesOf(ids []string) [][]byte {
	out := make([][]byte, len(ids))
	for i, id := range ids {
		out[i] = []byte(id)
	}
	return out
}
