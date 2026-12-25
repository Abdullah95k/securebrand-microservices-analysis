package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// The results of the pictures and videos fbs announces on its own topic
// (fb.media.ready.v1) can go out on analysis.media.v1 like the contract's
// (analysis.media.facebook_results), under the contract's IDs. Here they stay
// under fbs's own: a bare UUID, and "fb:page:<n>" for the account.
// media_analyses.fb_result keeps what became of each.
const (
	FBSent        = "sent"
	FBNoFileID    = "no_file_id"   // no ID the contract knows for the file
	FBNoOwnerID   = "no_owner_id"  // ... for its post, comment or account
	FBNoAccountID = "no_account"   // ... for the account it is filed under
	FBNotFollowed = "not_followed" // the picture of an account that isn't followed (a commenter's, D-097)
	FBErased      = "erased"       // the picture of an erased account
)

var (
	fbFile    = regexp.MustCompile(`^fb:media:[0-9A-Za-z_-]+$`)
	fbAccount = regexp.MustCompile(`^fb:account:([1-9][0-9]*|erased:[0-9A-Za-z_-]+)$`)
	fbOwner   = regexp.MustCompile(`^fb:((post|account):([1-9][0-9]*|erased:[0-9A-Za-z_-]+)|comment:[1-9][0-9]*)$`)
)

// publishedID is the ID a file's result goes out under, and its record's
// key: "fb:media:<uuid>" for a file of fbs's own, the contract's as it is.
func publishedID(mediaID string) string {
	if strings.Contains(mediaID, ":") {
		return mediaID
	}
	return "fb:media:" + mediaID
}

// fbPublished is a file of fbs's own under the contract's IDs, and FBSent or
// why its result isn't published.
func fbPublished(ctx context.Context, tx pgx.Tx, j core.MediaJob) (core.MediaJob, string, error) {
	j, outcome := fbIDs(j)
	if outcome != FBSent || ownerKind(j.OwnerContentID) != "account" {
		return j, outcome, nil
	}
	followed, err := followedAccounts(ctx, tx, []string{j.OwnerContentID})
	if err == nil && !followed[j.OwnerContentID] {
		outcome = FBNotFollowed
	}
	return j, outcome, err
}

// fbIDs is a file of fbs's own under the contract's IDs, and FBSent or which
// one it has no form for. An account's own picture goes out only when the
// account is followed (followedAccounts).
func fbIDs(j core.MediaJob) (core.MediaJob, string) {
	j.MediaID, j.OwnerContentID, j.SourceID = publishedID(j.MediaID), accountID(j.OwnerContentID), accountID(j.SourceID)
	switch {
	case !fbFile.MatchString(j.MediaID):
		return j, FBNoFileID
	case !fbOwner.MatchString(j.OwnerContentID):
		return j, FBNoOwnerID
	case !fbAccount.MatchString(j.SourceID):
		return j, FBNoAccountID
	}
	return j, FBSent
}

// followedAccounts says which of the accounts are followed: we have a post
// or comment filed under them, in either form of their ID. Each is looked up
// in the index (LATERAL ... LIMIT 1), so the whole table is never read.
func followedAccounts(ctx context.Context, tx pgx.Tx, accounts []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(accounts) == 0 {
		return out, nil
	}
	var ids, forms []string
	for _, a := range accounts {
		for _, f := range core.AccountForms(a) {
			ids, forms = append(ids, a), append(forms, f)
		}
	}
	rows, err := tx.Query(ctx, `SELECT x.id FROM unnest($1::text[], $2::text[]) x(id, form)
		CROSS JOIN LATERAL (SELECT 1 FROM analysis.content_items WHERE source_id = x.form LIMIT 1) c`, ids, forms)
	if err != nil {
		return nil, fmt.Errorf("followed accounts: %w", err)
	}
	var id string
	if _, err := pgx.ForEachRow(rows, []any{&id}, func() error { out[id] = true; return nil }); err != nil {
		return nil, fmt.Errorf("followed accounts: %w", err)
	}
	return out, nil
}

// publishFB publishes the result r of a file of fbs's own, or leaves it out,
// and keeps which.
func publishFB(ctx context.Context, tx pgx.Tx, r MediaResult, version int) (string, error) {
	stored := r.Job.MediaID
	j, outcome, err := fbPublished(ctx, tx, r.Job)
	if err != nil {
		return "", err
	}
	if outcome == FBSent {
		r.Job = j
		if err := publishMedia(ctx, tx, &r, version); err != nil {
			return "", err
		}
	}
	return outcome, markFB(ctx, tx, stored, outcome)
}

func markFB(ctx context.Context, tx pgx.Tx, mediaID, outcome string) error {
	_, err := tx.Exec(ctx, `UPDATE analysis.media_analyses SET fb_result = $2 WHERE media_id = $1`, mediaID, outcome)
	return err
}

// publishMedia puts a result on analysis.media.v1, with the names of its
// account and author as they are now. r.Job has the contract's IDs.
func publishMedia(ctx context.Context, tx pgx.Tx, r *MediaResult, version int) error {
	ev := mediaEvent(r, version)
	if err := mediaNames(ctx, tx, ev, r.OwnerTime); err != nil {
		return err
	}
	return outbox(ctx, tx, topics.AnalysisMedia, r.Job.MediaID, ev)
}

func (s *Store) countFB(outcomes map[string]int) {
	if s.FBResult == nil {
		return
	}
	for o, n := range outcomes {
		s.FBResult(o, n)
	}
}

// fbWaiting picks the stored results of fbs's own files not looked at yet
// (media_analyses_fb_waiting_idx).
const fbWaiting = `m.fb_result IS NULL AND m.media_id NOT LIKE '%:%' AND j.ack_format <> '` + core.AckContract + `'`

// PublishStoredFB sends out, newest first, up to limit of the results of
// fbs's own files that are stored and were never looked at, and returns how
// many by outcome (none left: empty). No AI call: the stored analysis goes
// out as it is, with its version. Each is looked at once, however often this
// runs and in however many processes.
func (s *Store) PublishStoredFB(ctx context.Context, limit int) (map[string]int, error) {
	var out map[string]int
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		out = map[string]int{}
		// The erasure lock comes before the rows', as in an erasure.
		if _, err := s.suppressions(ctx, tx, nil); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+mediaColumns+` FROM analysis.media_analyses m JOIN analysis.media_jobs j USING (media_id)
			WHERE `+fbWaiting+` ORDER BY m.analyzed_at DESC LIMIT $1 FOR UPDATE OF m SKIP LOCKED`, limit)
		if err != nil {
			return err
		}
		stored, err := scanMedia(rows)
		if err != nil {
			return err
		}
		for i := range stored {
			x := &stored[i]
			id := x.r.Job.MediaID
			own, err := s.suppressClaimed(ctx, tx, &x.r.Job)
			if err != nil {
				return err
			}
			if own {
				if err := markFB(ctx, tx, id, FBErased); err != nil {
					return err
				}
				out[FBErased]++
				continue
			}
			if x.r.OwnerTime, err = ownerTime(ctx, tx, x.r.Job.OwnerContentID); err != nil {
				return err
			}
			outcome, err := publishFB(ctx, tx, x.r, x.version)
			if err != nil {
				return err
			}
			out[outcome]++
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("stored facebook results: %w", err)
	}
	s.countFB(out)
	return out, nil
}

// StoredFBWaiting counts, by kind of file, the stored results of fbs's own
// files that PublishStoredFB hasn't looked at.
func (s *Store) StoredFBWaiting(ctx context.Context) (map[string]int64, error) {
	rows, err := s.DB.Query(ctx, `SELECT m.kind, count(*) FROM analysis.media_analyses m JOIN analysis.media_jobs j USING (media_id)
		WHERE `+fbWaiting+` GROUP BY 1`)
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	var kind string
	var n int64
	_, err = pgx.ForEachRow(rows, []any{&kind, &n}, func() error { out[kind] = n; return nil })
	return out, err
}

// mediaColumns are a stored result (m) and what is needed of its job (j).
const mediaColumns = `m.media_id, coalesce(m.owner_content_id, ''), m.platform, coalesce(m.source_id, ''), m.kind, m.analyzed_at,
	m.provider, m.model, m.prompt_version, m.taxonomy_version, m.result, m.version, j.ack_format, coalesce(j.role, '')`

type storedMedia struct {
	r       MediaResult
	version int
}

// scanMedia reads rows of mediaColumns.
func scanMedia(rows pgx.Rows) ([]storedMedia, error) {
	defer rows.Close()
	var out []storedMedia
	for rows.Next() {
		var x storedMedia
		var res []byte
		j, p := &x.r.Job, &x.r.Prov
		if err := rows.Scan(&j.MediaID, &j.OwnerContentID, &j.Platform, &j.SourceID, &j.Kind, &p.AnalyzedAt, &p.Provider, &p.Model,
			&p.PromptVersion, &p.TaxonomyVersion, &res, &x.version, &j.AckFormat, &j.Role); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(res, &x.r.Result); err != nil {
			return nil, fmt.Errorf("media %s: stored result: %w", j.MediaID, err)
		}
		p.Route = core.RouteImage
		if j.IsVideo() {
			p.Route = core.RouteVideo
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// ownerTime is the creation time of the post or comment a file is in, which
// finds its author for the record; zero when it isn't stored.
func ownerTime(ctx context.Context, tx pgx.Tx, owner string) (time.Time, error) {
	var at time.Time
	if owner == "" {
		return at, nil
	}
	err := tx.QueryRow(ctx, `SELECT created_at FROM analysis.content_index WHERE content_id = $1`, owner).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return at, nil
	}
	return at, err
}

// The faces of fbs's own files go on analysis.media_faces.v1 as the
// contract's do, from the publish job (PublishFaces), under the same IDs and
// for the same files as the results.

// fbUnreadable: the face server couldn't read the file, so it has no record.
const fbUnreadable = "unreadable"

func markFBFaces(ctx context.Context, tx pgx.Tx, mediaIDs []string, outcome string) error {
	if len(mediaIDs) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE analysis.face_media SET fb_result = $2 WHERE media_id = ANY($1)`, mediaIDs, outcome)
	return err
}

// queueVisibleFaces queues what the first published media item of these
// files changes for readers: their faces' groups, which count it, and the
// open proposals waiting for it.
func queueVisibleFaces(ctx context.Context, tx pgx.Tx, shas []string) error {
	if len(shas) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO analysis.face_publish_queue (topic, key)
		SELECT 'group', f.group_id::text FROM analysis.faces f WHERE f.sha256 = ANY($1) AND f.group_id IS NOT NULL
		UNION SELECT 'proposal', p.proposal_id::text FROM analysis.face_proposals p JOIN analysis.faces f ON f.face_id = p.face_id
		WHERE p.state = 'open' AND f.sha256 = ANY($1)
		UNION SELECT 'proposal', p.proposal_id::text FROM analysis.face_proposals p JOIN analysis.faces f ON f.group_id = p.group_id
		WHERE p.state = 'open' AND f.sha256 = ANY($1)
		UNION SELECT 'proposal', p.proposal_id::text FROM analysis.face_proposals p JOIN analysis.faces f ON f.group_id = p.other_group_id
		WHERE p.state = 'open' AND f.sha256 = ANY($1)`, shas)
	return err
}

// fbFacesWaiting picks fbs's own files whose faces were looked for before
// they were published (face_media_fb_waiting_idx).
const fbFacesWaiting = `m.fb_result IS NULL AND m.media_id NOT LIKE '%:%' AND j.ack_format <> '` + core.AckContract + `'`

// QueueStoredFBFaces queues up to limit of them for the publish job, oldest
// first, and returns how many. One queued already isn't queued again.
func (s *Store) QueueStoredFBFaces(ctx context.Context, limit int) (int64, error) {
	tag, err := s.DB.Exec(ctx, `INSERT INTO analysis.face_publish_queue (topic, key)
		SELECT DISTINCT 'media', x.media_id FROM (
			SELECT m.media_id FROM analysis.face_media m JOIN analysis.media_jobs j USING (media_id)
			WHERE `+fbFacesWaiting+` AND NOT EXISTS (SELECT 1 FROM analysis.face_publish_queue q WHERE q.topic = 'media' AND q.key = m.media_id)
			ORDER BY m.linked_at LIMIT $1) x`, limit)
	return tag.RowsAffected(), err
}

// StoredFBFacesWaiting counts them.
func (s *Store) StoredFBFacesWaiting(ctx context.Context) (int64, error) {
	var n int64
	err := s.DB.QueryRow(ctx, `SELECT count(DISTINCT m.media_id) FROM analysis.face_media m JOIN analysis.media_jobs j USING (media_id)
		WHERE `+fbFacesWaiting).Scan(&n)
	return n, err
}
