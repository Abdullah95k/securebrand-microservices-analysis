package store

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"
	mediav1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/media/v1"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
	fbv1 "github.com/abdullah95k/securebrand-microservices/gen/go/securebrand/fb/v1"
)

// InsertMediaJobs stores announced media files. A re-announcement
// (FAILED_RETRYABLE answer, collector retry) makes a finished job pending
// again only if it failed. Jobs of erased subjects are acknowledged at once
// as processed so the file is deleted.
func (s *Store) InsertMediaJobs(ctx context.Context, jobs []*core.MediaJob, consumer string) (int, error) {
	n := 0
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		n = 0
		// An erased account's pictures aren't kept; its other files are,
		// under its replacement (D-098).
		var ids []string
		for _, j := range jobs {
			ids = append(ids, mediaAccounts(j)...)
		}
		sup, err := s.suppressions(ctx, tx, ids)
		if err != nil {
			return err
		}
		for _, j := range jobs {
			if j.MediaID == "" || j.Bucket == "" || j.Key == "" {
				continue
			}
			own := suppressMedia(sup, j)
			if !own {
				if own, err = s.withdrawn(ctx, tx, j); err != nil {
					return err
				}
			}
			if own {
				if err := ackTx(ctx, tx, j, consumer, "skipped", "erased_subject", "erased subject"); err != nil {
					return err
				}
				s.countReplaced("pictures", 1)
				continue
			}
			var erased bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.erased_subjects WHERE subject_type = 'source' AND subject_key = $1)`,
				j.SourceID).Scan(&erased); err != nil {
				return err
			}
			if erased {
				if err := ackTx(ctx, tx, j, consumer, "skipped", "erased_subject", "erased subject"); err != nil {
					return err
				}
				continue
			}
			tag, err := tx.Exec(ctx, `INSERT INTO analysis.media_jobs (media_id, owner_content_id, platform, source_id, kind, bucket, key,
				size_bytes, content_type, duration_ms, alt_text, delete_after, ack_format, state, role, sha256, attempt, owner_kind, page)
				VALUES ($1, NULLIF($2,''), $3, NULLIF($4,''), $5, $6, $7, $8, NULLIF($9,''), $10, NULLIF($11,''), $12, $13, 'pending',
					NULLIF($14,''), NULLIF($15,''), $16, NULLIF($17,''),
					$18 AND EXISTS (SELECT 1 FROM analysis.content_items WHERE source_id = ANY($19)))
				ON CONFLICT (media_id) DO UPDATE SET bucket = EXCLUDED.bucket, key = EXCLUDED.key, delete_after = EXCLUDED.delete_after,
					sha256 = EXCLUDED.sha256, attempt = EXCLUDED.attempt,
					owner_kind = coalesce(EXCLUDED.owner_kind, analysis.media_jobs.owner_kind), page = EXCLUDED.page,
					state = 'pending', tries = 0, not_before = now(), lease_until = NULL
				WHERE analysis.media_jobs.state = 'failed'`,
				j.MediaID, j.OwnerContentID, j.Platform, j.SourceID, j.Kind, j.Bucket, j.Key, j.Size, j.ContentType, j.DurationMS,
				j.AltText, nullTime(j.DeleteAfter), j.AckFormat, j.Role, j.Sha256, j.Attempt, j.OwnerKind,
				s.PagesFirst && j.OwnPicture(), core.AccountForms(j.SourceID))
			if err != nil {
				return err
			}
			n += int(tag.RowsAffected())
			if s.PostWait.Client > 0 && tag.RowsAffected() > 0 {
				if _, err := tx.Exec(ctx, filesFirstSQL+` AND media_id = $1 AND EXISTS (
					SELECT 1 FROM analysis.media_waits WHERE content_id = $2 AND client AND kind IN ('`+waitFirst+`', '`+waitNoText+`'))`,
					j.MediaID, j.OwnerContentID); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return n, err
}

// mediaAccounts are the account IDs a file names, as an erasure names them
// (accountID): its source's, its owner's, and its post's, when that is filed
// under its account's number.
func mediaAccounts(j *core.MediaJob) []string {
	return []string{accountID(j.SourceID), accountID(j.OwnerContentID), core.PostAccount(j.OwnerContentID)}
}

// accountID is an account's ID in the contract's form: what fbs announces
// itself is filed under "fb:page:<n>", the contract's "fb:account:<n>". Any
// other ID is as it is.
func accountID(id string) string { return core.AccountForms(id)[0] }

// suppressMedia puts the replacement of each erased account the file names
// in its place. own reports a picture that describes the account (its profile
// picture or banner, the cover of a sound it made): nothing of it is kept.
func suppressMedia(sup map[string]string, j *core.MediaJob) (own bool) {
	if rep, ok := sup[accountID(j.OwnerContentID)]; ok {
		if j.Describes(j.OwnerContentID) {
			return true
		}
		j.ReplaceAccount(j.OwnerContentID, rep)
	} else if rep, ok := sup[core.PostAccount(j.OwnerContentID)]; ok {
		j.OwnerContentID = core.ErasedPost(rep)
	}
	if rep, ok := sup[accountID(j.SourceID)]; ok {
		if j.Describes(j.SourceID) {
			return true
		}
		j.ReplaceAccount(j.SourceID, rep)
	}
	return false
}

// suppressClaimed does the same for a file claimed before its account was
// erased, as its result is stored (what describes the account was, or is
// about to be, erased with its job: eraseAccount). It counts nothing: the
// file was counted, or not yet replaced, when it was announced. A sound's
// cover withdrawn meanwhile is own as well.
func (s *Store) suppressClaimed(ctx context.Context, tx pgx.Tx, j *core.MediaJob) (own bool, err error) {
	sup, err := s.suppressions(ctx, tx, mediaAccounts(j))
	if err != nil {
		return false, err
	}
	if suppressMedia(sup, j) {
		return true, nil
	}
	return s.withdrawn(ctx, tx, j)
}

// MediaOrder is which pending files a media claim takes, and in what
// order. The zero value: all of them, nearest deadline first.
type MediaOrder struct {
	// Newest > 0: only the files announced within it, newest first
	// (analysis.media.recent_first), of the first of Turns that has one.
	Newest time.Duration
	Turns  []MediaTurn
	// DueWithin > 0 (and no Newest): only the files due within it, nearest
	// deadline first (analysis.media.deadline_within).
	DueWithin time.Duration
	// Pages: only the pages' own pictures and the files that posts wait for
	// most (media_jobs.page), the longest
	// due first; the rest of the order doesn't matter then.
	Pages bool
	// Files leaves out the files marked as history (NewFiles), or all
	// others (OldFiles).
	Files MediaFiles
	// Whose leaves out the accounts' own pictures (PostFiles), or all others
	// (AccountPictures). Turns say it themselves.
	Whose MediaWhose
}

// MediaWhose says whose files a claim takes.
type MediaWhose int

// Everybody's, those of posts and comments, or the accounts' own pictures.
const (
	Everybodys MediaWhose = iota
	PostFiles
	AccountPictures
)

// MediaFiles says which files a claim takes by the age of their post or
// comment (MarkMediaHistory).
type MediaFiles int

// All files, those not marked as history, or only the marked ones.
const (
	AllFiles MediaFiles = iota
	NewFiles
	OldFiles
)

// MediaTurn is a group of files that new files take turns by: a platform's
// files of posts and comments, or (Own) its accounts' own pictures.
type MediaTurn struct {
	Platform string
	Own      bool
}

// mediaOwn is 1 for an account's own picture, as media_jobs_new_turns_idx,
// media_jobs_posts_due_idx and media_jobs_accounts_due_idx have it.
const mediaOwn = `(CASE WHEN role IN ('profile_picture', 'banner') THEN 1 ELSE 0 END)`

// MediaTurns is the order in which turn n (0, 1, ...) asks the platforms for
// their newest file: of posts and comments, or (own) of the accounts' own
// pictures. A turn whose files are all done goes to the next.
func MediaTurns(platforms []string, n uint64, own bool) []MediaTurn {
	k := uint64(len(platforms))
	var out []MediaTurn
	for i := range k {
		out = append(out, MediaTurn{Platform: platforms[(n%k+i)%k], Own: own})
	}
	return out
}

// MediaPlatforms lists the platforms with pending files not marked as
// history, skipping from one to the next through media_jobs_new_turns_idx
// rather than reading every file.
func (s *Store) MediaPlatforms(ctx context.Context) ([]string, error) {
	rows, err := s.DB.Query(ctx, `
		WITH RECURSIVE p AS (
			(SELECT platform FROM analysis.media_jobs WHERE state = 'pending' AND NOT history ORDER BY platform LIMIT 1)
			UNION ALL
			SELECT (SELECT m.platform FROM analysis.media_jobs m WHERE m.state = 'pending' AND NOT m.history AND m.platform > p.platform
			        ORDER BY m.platform LIMIT 1)
			FROM p WHERE p.platform IS NOT NULL)
		SELECT platform FROM p WHERE platform IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// ClaimMediaJobs leases pending jobs in order o (nearest deadline first,
// unless o.Newest).
//
// With imagesOnly, videos are left out (core.MediaJob.IsVideo's kinds)
// unless their deadline is within framesDue: the worker asks for that while
// every speech-to-text slot is busy, so it takes images instead of claiming
// a video only to put it back, and a video near its deadline is analysed
// from its frames rather than lost.
func (s *Store) ClaimMediaJobs(ctx context.Context, limit int, lease time.Duration, imagesOnly bool, framesDue time.Duration, o MediaOrder) ([]core.MediaJob, error) {
	// Each order has its own partial index on the pending files:
	// media_jobs_recent_idx (received_at) and media_jobs_due_idx
	// (delete_after), media_jobs_new_turns_idx for o.Turns, and with o.Whose
	// media_jobs_posts_due_idx (with o.Files) and
	// media_jobs_accounts_due_idx, so that a claim of new files doesn't read
	// past the many old ones held for the budget, nor one of posts' files
	// past a million accounts' pictures. A window is in the statement only
	// when set, as a plain range on the indexed column, so even a reused
	// (generic) plan stops at the window's end rather than reading every
	// pending file when none is in it.
	args := []any{limit, lease.Seconds(), imagesOnly, framesDue.Seconds()}
	order, window := "delete_after NULLS LAST, received_at", ""
	const newest = "AND received_at >= now() - make_interval(secs => $5)"
	turns := false
	switch {
	case o.Pages:
		order, window = "not_before", "AND page" // media_jobs_page_idx
	case o.Newest > 0 && len(o.Turns) > 0:
		// The newest of each group in turn, the first group first.
		turns = true
		order, window = "received_at DESC", newest+" AND platform = g.platform AND "+mediaOwn+" = g.own"
		var platforms []string
		var own []int32
		for _, t := range o.Turns {
			platforms = append(platforms, t.Platform)
			own = append(own, map[bool]int32{true: 1}[t.Own])
		}
		args = append(args, o.Newest.Seconds(), platforms, own)
	case o.Newest > 0:
		order, window = "received_at DESC", newest
		args = append(args, o.Newest.Seconds())
	case o.DueWithin > 0:
		window = "AND delete_after < now() + make_interval(secs => $5)"
		args = append(args, o.DueWithin.Seconds())
	}
	switch o.Files {
	case NewFiles:
		window += " AND NOT history"
	case OldFiles:
		window += " AND history"
	}
	switch o.Whose {
	case PostFiles:
		window += " AND " + mediaOwn + " = 0"
	case AccountPictures:
		window += " AND " + mediaOwn + " = 1"
	}
	claim := `SELECT media_id FROM analysis.media_jobs
			WHERE state = 'pending' AND not_before <= now() AND (lease_until IS NULL OR lease_until < now())
			  AND NOT ($3 AND kind IN ('video', 'reel', 'comment_video')
			           AND (delete_after IS NULL OR delete_after >= now() + make_interval(secs => $4)))
			  ` + window + `
			ORDER BY ` + order + ` LIMIT $1 FOR UPDATE SKIP LOCKED`
	if turns {
		claim = `SELECT x.media_id FROM unnest($6::text[], $7::int[]) WITH ORDINALITY AS g(platform, own, n)
			CROSS JOIN LATERAL (` + claim + `) x ORDER BY g.n LIMIT $1`
	}
	rows, err := s.DB.Query(ctx, `
		WITH c AS (
			`+claim+`)
		UPDATE analysis.media_jobs m SET lease_until = now() + make_interval(secs => $2), tries = m.tries + 1
		FROM c WHERE m.media_id = c.media_id
		RETURNING `+mediaJobColumns, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.MediaJob
	for rows.Next() {
		j, err := scanMediaJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// mediaJobColumns are a job's (m) as scanMediaJob reads them.
const mediaJobColumns = `m.media_id, coalesce(m.owner_content_id, ''), m.platform, coalesce(m.source_id, ''), m.kind, m.bucket, m.key,
	coalesce(m.size_bytes, 0), coalesce(m.content_type, ''), coalesce(m.duration_ms, 0), coalesce(m.alt_text, ''),
	m.delete_after, m.ack_format, m.tries, coalesce(m.role, ''), coalesce(m.sha256, ''),
	m.attempt, m.received_at, coalesce(m.owner_kind, ''), m.history, m.batch_off,
	m.last_error IS NOT DISTINCT FROM '` + CommentNotChosen + `'`

// scanMediaJob reads mediaJobColumns, and what the query has after them.
func scanMediaJob(row pgx.Row, more ...any) (core.MediaJob, error) {
	var j core.MediaJob
	// No deadline: NULL (pgx can't scan 'infinity' into a time.Time).
	var del *time.Time
	err := row.Scan(append([]any{&j.MediaID, &j.OwnerContentID, &j.Platform, &j.SourceID, &j.Kind, &j.Bucket, &j.Key, &j.Size,
		&j.ContentType, &j.DurationMS, &j.AltText, &del, &j.AckFormat, &j.Tries, &j.Role, &j.Sha256, &j.Attempt, &j.ReceivedAt,
		&j.OwnerKind, &j.History, &j.BatchOff, &j.NotChosen}, more...)...)
	if del != nil {
		j.DeleteAfter = *del
	}
	return j, err
}

// MediaResult is a finished media analysis.
type MediaResult struct {
	Job       core.MediaJob
	Result    core.MediaResult
	Prov      core.Provenance
	OwnerTime time.Time // the owner item's creation time, for mentions
	Consumer  string
	CostUSD   float64
	// SkipReason, set when the job is acknowledged without analysis, is a
	// short code ("policy:sticker/attachment", "route_disabled", "refused").
	SkipReason string
	// ReusedFrom is the media whose analysis of the identical file (same
	// SHA-256) this result copies; no provider was called.
	ReusedFrom string
	// Cover is the post's cover that was read with this video (TakeCover):
	// it is acknowledged with it.
	Cover *core.MediaJob
}

// FinishMedia stores a media analysis (or a policy skip), its logo and
// entity mentions, and the acknowledgement, in one transaction. An account
// erased while its file was analysed gives way to its replacement; its own
// picture's result is dropped (the erasure acknowledges the file).
func (s *Store) FinishMedia(ctx context.Context, r MediaResult) error {
	if r.SkipReason == "" {
		if err := s.EnsureMonths(ctx, r.OwnerTime); err != nil {
			return err
		}
	}
	var fb string // what became of the result of a file of fbs's own
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		fb = ""
		j := &r.Job
		if own, err := s.suppressClaimed(ctx, tx, j); err != nil || own {
			return err
		}
		if r.SkipReason != "" {
			if _, err := tx.Exec(ctx, `UPDATE analysis.media_jobs SET state = 'skipped', last_error = $2, done_at = now(), lease_until = NULL,
				batch_request = NULL, batch_context = NULL WHERE media_id = $1`, j.MediaID, r.SkipReason); err != nil {
				return err
			}
			return ackTx(ctx, tx, j, r.Consumer, "skipped", r.SkipReason, "")
		}
		if len(r.Result.QRCodes) > 0 {
			erased, err := ofErasedAccount(ctx, tx, j)
			if err != nil {
				return err
			}
			if erased {
				r.Result.QRCodes = nil
			}
		}
		res, err := json.Marshal(r.Result)
		if err != nil {
			return err
		}
		logos, _ := json.Marshal(r.Result.Logos)
		var version int
		if err := tx.QueryRow(ctx, `INSERT INTO analysis.media_analyses (media_id, owner_content_id, platform, source_id, kind, analyzed_at,
			provider, model, prompt_version, taxonomy_version, description, text_in_image, transcript, logos, result, ad_type, legal,
			sha256, reused_from)
			VALUES ($1, NULLIF($2,''), $3, NULLIF($4,''), $5, $6, $7, $8, $9, $10, NULLIF($11,''), NULLIF($12,''), NULLIF($13,''), $14, $15,
				NULLIF($16,''), $17, NULLIF($18,''), NULLIF($19,''))
			ON CONFLICT (media_id) DO UPDATE SET analyzed_at = EXCLUDED.analyzed_at, provider = EXCLUDED.provider, model = EXCLUDED.model,
				prompt_version = EXCLUDED.prompt_version, taxonomy_version = EXCLUDED.taxonomy_version, description = EXCLUDED.description,
				text_in_image = EXCLUDED.text_in_image, transcript = EXCLUDED.transcript, logos = EXCLUDED.logos, result = EXCLUDED.result,
				ad_type = EXCLUDED.ad_type, legal = EXCLUDED.legal, sha256 = EXCLUDED.sha256, reused_from = EXCLUDED.reused_from,
				version = analysis.next_version(analysis.media_analyses.version), fb_result = NULL
			RETURNING version`,
			j.MediaID, j.OwnerContentID, j.Platform, j.SourceID, j.Kind, r.Prov.AnalyzedAt, r.Prov.Provider, r.Prov.Model,
			r.Prov.PromptVersion, r.Prov.TaxonomyVersion, r.Result.Description, r.Result.TextInImage, r.Result.Transcript, logos, res,
			r.Result.AdType, nilIfNone(r.Result.Legal), j.Sha256, r.ReusedFrom).Scan(&version); err != nil {
			return err
		}
		// Logos and entities become mentions of the media item itself, so
		// they count in the entity rollups with the owner's source.
		mediaContent := "media:" + j.MediaID
		// Earlier mentions of this media, whatever owner time they were
		// stored under; their days are rebuilt.
		if _, err := tx.Exec(ctx, `WITH d AS (DELETE FROM analysis.entity_mentions WHERE content_id = $1 RETURNING day)
			INSERT INTO analysis.rollup_dirty (day) SELECT DISTINCT day FROM d ON CONFLICT (day) DO UPDATE SET marked_at = now()`,
			mediaContent); err != nil {
			return err
		}
		origin := "image"
		if j.IsVideo() {
			origin = "video"
		}
		ents := mediaEntities(&r.Result, origin)
		day := s.Day(r.OwnerTime)
		for ord, e := range ents {
			if _, err := tx.Exec(ctx, `INSERT INTO analysis.entity_mentions (created_at, content_id, version, ord, day, platform, source_id, kind,
				entity_id, name, entity_type, sentiment, score, confidence, aspect, origin, topics)
				VALUES ($1,$2,1,$3,$4,$5,$6,$7,NULLIF($8,''),$9,$10,$11,$12,$13,$14,$15,$16)`,
				r.OwnerTime, mediaContent, ord, day, j.Platform, j.SourceID, origin, e.ID, e.Name, e.Type, cmp.Or(e.Sentiment, Unjudged), e.Score,
				e.Confidence, e.Aspect, origin, r.Result.Topics); err != nil {
				return err
			}
		}
		if len(ents) > 0 {
			if _, err := tx.Exec(ctx, `INSERT INTO analysis.rollup_dirty (day) VALUES ($1) ON CONFLICT (day) DO UPDATE SET marked_at = now()`, day); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE analysis.media_jobs SET state = 'done', done_at = now(), lease_until = NULL, last_error = NULL,
			batch_request = NULL, batch_context = NULL WHERE media_id = $1`, j.MediaID); err != nil {
			return err
		}
		// Published for media announced through the contract; results of
		// fbs's own media stay in Postgres unless FBResults is on.
		switch {
		case j.AckFormat == core.AckContract:
			err = publishMedia(ctx, tx, &r, version)
		case s.FBResults:
			fb, err = publishFB(ctx, tx, r, version)
		}
		if err != nil {
			return err
		}
		if r.Cover != nil {
			if err := s.finishCover(ctx, tx, r.Cover, r.Consumer); err != nil {
				return err
			}
		}
		return ackTx(ctx, tx, j, r.Consumer, "processed", "", "")
	})
	if err == nil && fb != "" {
		s.countFB(map[string]int{fb: 1})
	}
	return err
}

// mediaAuthor is the account a file is from, given its owner (o) and source
// (s) as SQL: the author of the post or comment it is in, that item's
// source when it names no author, the file's own source when the item isn't
// stored.
const mediaAuthor = `coalesce((SELECT coalesce(NULLIF(i.author_id, ''), i.source_id) FROM analysis.content_index ci
	JOIN analysis.content_items i ON i.created_at = ci.created_at AND i.content_id = ci.content_id WHERE ci.content_id = %s), %s, '')`

// ofErasedAccount reports whether a file is from an erased account, known
// here by its replacement ID: the codes in its pictures (a phone number, a
// link to a profile) are then not kept (the owner's D-098).
func ofErasedAccount(ctx context.Context, tx pgx.Tx, j *core.MediaJob) (bool, error) {
	if core.IsReplacementID(j.OwnerContentID) {
		return true, nil
	}
	var author string
	if err := tx.QueryRow(ctx, `SELECT `+fmt.Sprintf(mediaAuthor, "$1::text", "$2::text"), j.OwnerContentID, j.SourceID).Scan(&author); err != nil {
		return false, fmt.Errorf("media author: %w", err)
	}
	return core.IsReplacementID(author), nil
}

// Unjudged stands for the mood in the mentions of a file that was only
// perceived (analysis.media.perceive_only): nobody was asked for one, which is
// not the same as neutral.
const Unjudged = "none"

// mediaEntities merges logos into the entity list (a logo is a mention with
// the image's sentiment: of a brand, unless its type is known).
func mediaEntities(m *core.MediaResult, origin string) []core.Entity {
	var out []core.Entity
	seen := map[string]bool{}
	for _, e := range m.Entities {
		k := e.ID
		if k == "" {
			k = e.Type + ":" + e.Name
		}
		seen[k] = true
		e.Origin = origin
		out = append(out, e)
	}
	for _, l := range m.Logos {
		typ := cmp.Or(l.Type, "brand")
		k := l.ID
		if k == "" {
			k = typ + ":" + l.Name
		}
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, core.Entity{ID: l.ID, Name: l.Name, Type: typ, Sentiment: m.Sentiment, Score: m.Score,
			Confidence: l.Confidence, Aspect: "general", Origin: origin})
	}
	return out
}

// ContractConsumer is sb-analysis's name in the contract's registry
// (registry/platforms.yaml, consumers): what its acknowledgements on
// content.media.processed.v1 carry, and what producers list in
// required_consumers.
const ContractConsumer = "sb-analysis"

func mediaEvent(r *MediaResult, version int) *analysisv1.MediaAnalysis {
	m := &r.Result
	// Version 1 (before migration 00052, when versions counted from 1)
	// keeps the ID it always had; every other one, a republish under a
	// replacement ID with the same analysis time included, is told apart
	// by its version.
	eventID := r.Job.MediaID + ":" + r.Prov.AnalyzedAt.UTC().Format(time.RFC3339Nano)
	if version > 1 {
		eventID = fmt.Sprintf("%s:%d", r.Job.MediaID, version)
	}
	ev := &analysisv1.MediaAnalysis{
		EventId: eventID, MediaId: r.Job.MediaID,
		OwnerId: r.Job.OwnerContentID, OwnerKind: ownerKind(r.Job.OwnerContentID), Platform: core.PlatformCode(r.Job.MediaID),
		AccountId: r.Job.SourceID, Type: mediaType(r.Job.Kind),
		TextInImage: m.TextInImage, Description: m.Description, Labels: m.Labels,
		PeopleCount: int32(m.PeopleCount), Topics: m.Topics, Transcript: m.Transcript, TranscriptLang: m.TranscriptLang,
		TranscriptSource: m.TranscriptSource, AdType: m.AdType, Legal: m.Legal,
		Provenance: &analysisv1.Provenance{Producer: Producer, ProducerVersion: ProducerVersion, Provider: r.Prov.Provider,
			Model: r.Prov.Model, PromptVersion: r.Prov.PromptVersion, TaxonomyVersion: r.Prov.TaxonomyVersion,
			SchemaVersion: r.Prov.SchemaVersion, Route: r.Prov.Route, Lane: r.Prov.Lane,
			AnalyzedAt: timestamppb.New(r.Prov.AnalyzedAt), Purpose: "current", Fallback: r.Prov.Fallback,
			AnalysisVersion: uint32(max(version, 1))}, // #nosec G115 -- a re-analysis count
	}
	// Unset for a file that was only perceived (contract v1.23.0).
	if m.Sentiment != "" {
		ev.Sentiment = &analysisv1.Sentiment{Label: m.Sentiment, Score: float32(m.Score), Confidence: float32(m.Confidence)}
	}
	for _, c := range m.QRCodes {
		ev.QrCodes = append(ev.QrCodes, &analysisv1.QrCode{Kind: qrKinds[c.Kind], Content: c.Content, Domain: c.Domain, Phone: c.Phone,
			MerchantId: c.MerchantID, ContentWithheld: c.Withheld, FrameMs: c.FrameMS})
	}
	if s := m.Screenshot; s != nil {
		ev.Screenshot = &analysisv1.CustomerScreenshot{Kind: shotKinds[s.Kind], EntityId: s.EntityID, EntityName: s.EntityName,
			DownloadMbps: s.DownloadMbps, UploadMbps: s.UploadMbps, PingMs: s.PingMS, Amount: s.Amount, Currency: s.Currency,
			ErrorText: s.ErrorText, Confidence: float32(s.Confidence)}
	}
	if c := m.NewsCard; c != nil {
		ev.NewsCard = &analysisv1.NewsCard{Kind: cardKinds[c.Kind], ClaimedEntityId: c.ClaimedID, ClaimedName: c.ClaimedName,
			Headline: c.Headline, SpeakerEntityId: c.SpeakerID, SpeakerName: c.SpeakerName, PrintedDate: c.PrintedDate,
			Confidence: float32(c.Confidence)}
	}
	for _, l := range m.Logos {
		ev.Logos = append(ev.Logos, &analysisv1.Logo{EntityId: l.ID, Name: l.Name, Confidence: float32(l.Confidence)})
	}
	// Image and video mentions are always the AI's.
	for _, e := range m.Entities {
		em := &analysisv1.EntityMention{EntityId: e.ID, Name: e.Name, Type: e.Type, Aspect: e.Aspect,
			Origin: e.Origin}
		if e.Sentiment != "" {
			em.Sentiment = &analysisv1.Sentiment{Label: e.Sentiment, Score: float32(e.Score)}
		}
		matchedBy(em, false, e.Confidence)
		ev.Entities = append(ev.Entities, em)
	}
	return ev
}

var shotKinds = map[string]analysisv1.ScreenshotKind{
	core.ShotSpeedTest:     analysisv1.ScreenshotKind_SCREENSHOT_KIND_SPEED_TEST,
	core.ShotNoSignal:      analysisv1.ScreenshotKind_SCREENSHOT_KIND_NO_SIGNAL,
	core.ShotAppError:      analysisv1.ScreenshotKind_SCREENSHOT_KIND_APP_ERROR,
	core.ShotFailedPayment: analysisv1.ScreenshotKind_SCREENSHOT_KIND_FAILED_PAYMENT,
	core.ShotSupportChat:   analysisv1.ScreenshotKind_SCREENSHOT_KIND_SUPPORT_CHAT,
}

var cardKinds = map[string]analysisv1.NewsCardKind{
	core.CardNews:  analysisv1.NewsCardKind_NEWS_CARD_KIND_NEWS,
	core.CardQuote: analysisv1.NewsCardKind_NEWS_CARD_KIND_QUOTE,
}

var qrKinds = map[string]analysisv1.QrKind{
	core.QRLink:    analysisv1.QrKind_QR_KIND_LINK,
	core.QRPhone:   analysisv1.QrKind_QR_KIND_PHONE,
	core.QRPayment: analysisv1.QrKind_QR_KIND_PAYMENT,
	core.QRWiFi:    analysisv1.QrKind_QR_KIND_WIFI,
	core.QROther:   analysisv1.QrKind_QR_KIND_OTHER,
}

// ownerKind is the entity kind of a contract ID ("post", "comment", ...).
func ownerKind(id string) string {
	parts := strings.SplitN(id, ":", 3)
	if len(parts) == 3 {
		return parts[1]
	}
	return ""
}

func mediaType(kind string) contentv1.MediaType {
	switch kind {
	case "video", "reel", "comment_video":
		return contentv1.MediaType_MEDIA_TYPE_VIDEO
	case "comment_gif", "gif":
		return contentv1.MediaType_MEDIA_TYPE_GIF
	case "sticker":
		return contentv1.MediaType_MEDIA_TYPE_STICKER
	case "audio":
		return contentv1.MediaType_MEDIA_TYPE_AUDIO
	case "document":
		return contentv1.MediaType_MEDIA_TYPE_DOCUMENT
	}
	return contentv1.MediaType_MEDIA_TYPE_IMAGE
}

// FailMedia records a failed attempt: code is a short reason ("too_large",
// "undecodable", "gone"...), detail the error. A permanent failure, or a
// retryable one out of tries, acknowledges the file as failed (the
// collector deletes it, or re-announces it for FAILED_RETRYABLE);
// otherwise the job is retried with a backoff. A job whose file was
// reported deleted meanwhile is left as it is.
func (s *Store) FailMedia(ctx context.Context, j core.MediaJob, consumer, code, detail string, permanent bool, maxTries int) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var tries int
		var state string
		if err := tx.QueryRow(ctx, `SELECT tries, state FROM analysis.media_jobs WHERE media_id = $1 FOR UPDATE`, j.MediaID).
			Scan(&tries, &state); err != nil {
			return err
		}
		if state != "pending" {
			return nil
		}
		if !permanent && tries < maxTries {
			_, err := tx.Exec(ctx, `UPDATE analysis.media_jobs SET lease_until = NULL, last_error = left($2, 500),
				not_before = now() + make_interval(secs => least(1800, 30 * power(2, tries))) WHERE media_id = $1`, j.MediaID, detail)
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE analysis.media_jobs SET state = 'failed', lease_until = NULL, last_error = left($2, 500), done_at = now(),
			batch_request = NULL, batch_context = NULL WHERE media_id = $1`, j.MediaID, detail); err != nil {
			return err
		}
		status := "failed_permanent"
		if !permanent {
			status = "failed_retryable"
		}
		return ackTx(ctx, tx, &j, consumer, status, code, detail)
	})
}

// ackTx writes the acknowledgement to the outbox, in the announcer's
// format. status is processed, skipped, failed_permanent or
// failed_retryable; reason a short code (skips and failures), detail the
// error. fbs's format has no SKIPPED status and no reason: a skip is
// PROCESSED there, as before.
func ackTx(ctx context.Context, tx pgx.Tx, j *core.MediaJob, consumer, status, reason, detail string) error {
	now := timestamppb.Now()
	if j.AckFormat == core.AckContract {
		st := map[string]mediav1.ProcessStatus{"processed": mediav1.ProcessStatus_PROCESS_STATUS_PROCESSED,
			"skipped":          mediav1.ProcessStatus_PROCESS_STATUS_SKIPPED,
			"failed_permanent": mediav1.ProcessStatus_PROCESS_STATUS_FAILED_PERMANENT,
			"failed_retryable": mediav1.ProcessStatus_PROCESS_STATUS_FAILED_RETRYABLE}[status]
		// Every acknowledgement is an event of its own: a retried file is
		// acknowledged again under a new event_id.
		return outbox(ctx, tx, topics.ContentMediaProcessed, j.MediaID, &mediav1.MediaProcessed{
			EventId: uuid.NewString(), MediaId: j.MediaID, Consumer: ContractConsumer, Status: st, ProcessedAt: now,
			Error: cutErr(detail), Platform: core.PlatformCode(j.MediaID), Reason: reason})
	}
	st := map[string]fbv1.ProcessStatus{"processed": fbv1.ProcessStatus_PROCESS_STATUS_PROCESSED,
		"skipped":          fbv1.ProcessStatus_PROCESS_STATUS_PROCESSED,
		"failed_permanent": fbv1.ProcessStatus_PROCESS_STATUS_FAILED_PERMANENT,
		"failed_retryable": fbv1.ProcessStatus_PROCESS_STATUS_FAILED_RETRYABLE}[status]
	return outbox(ctx, tx, topics.MediaProcessd, j.MediaID, &fbv1.MediaProcessed{
		EventId: j.MediaID + ":" + consumer, MediaId: j.MediaID, Consumer: consumer, Status: st, ProcessedAt: now, Error: cutErr(detail)})
}

// MediaGone marks waiting jobs whose files were deleted from storage
// (content.media.deleted.v1): there is nothing left to analyse, and no
// acknowledgement is owed. A picture in a batch the provider has accepted
// isn't lost: its answer comes, so its job stays. It returns how many jobs
// it closed.
//
// A file that will never be stored (core.NeverStored) has no job. It is
// remembered, as nothing waits for it any more: a post that names it may come
// later than this.
func (s *Store) MediaGone(ctx context.Context, gone []*core.MediaGone) (int, error) {
	n := 0
	for _, g := range gone {
		id := core.FileID(g.MediaID)
		if g.Reason == core.NeverStored && (s.PostWait.For > 0 || s.PostWait.NoText) {
			if _, err := s.DB.Exec(ctx, `INSERT INTO analysis.media_never (media_id, platform) VALUES ($1, $2)
				ON CONFLICT (media_id) DO UPDATE SET at = now()`, id, g.Platform); err != nil {
				return n, err
			}
		}
		tag, err := s.DB.Exec(ctx, `UPDATE analysis.media_jobs SET state = 'gone', lease_until = NULL, done_at = now(),
			last_error = 'file deleted: ' || $2 WHERE media_id = ANY($1) AND state = 'pending' AND NOT EXISTS (
				SELECT 1 FROM analysis.provider_requests r WHERE r.request_id = batch_request AND r.batch_id IS NOT NULL AND r.status = 'submitted')`,
			core.FileForms(g.MediaID), g.Reason)
		if err != nil {
			return n, err
		}
		n += int(tag.RowsAffected())
	}
	return n, nil
}

// MediaBySHA returns the latest analysis of another media item with the
// same file (SHA-256), to reuse instead of analysing the file again.
func (s *Store) MediaBySHA(ctx context.Context, sha256, mediaID string) (from string, res core.MediaResult, prov core.Provenance, ok bool, err error) {
	if sha256 == "" {
		return "", res, prov, false, nil
	}
	return s.mediaResult(ctx, `sha256 = $1 AND media_id <> $2`, sha256, mediaID)
}

// MediaByID returns the stored analysis of a media item.
func (s *Store) MediaByID(ctx context.Context, mediaID string) (from string, res core.MediaResult, prov core.Provenance, ok bool, err error) {
	return s.mediaResult(ctx, `media_id = $1`, mediaID)
}

// MediaIsFile reports whether the media item was announced with this file
// (SHA-256).
func (s *Store) MediaIsFile(ctx context.Context, mediaID, sha256 string) (ok bool, err error) {
	if sha256 == "" {
		return false, nil
	}
	err = s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.media_jobs WHERE media_id = $1 AND sha256 = $2)`, mediaID, sha256).Scan(&ok)
	return ok, err
}

// mediaResult is the latest stored analysis of those that where finds.
func (s *Store) mediaResult(ctx context.Context, where string, args ...any) (from string, res core.MediaResult, prov core.Provenance, ok bool, err error) {
	var raw []byte
	err = s.DB.QueryRow(ctx, `SELECT media_id, result, provider, model, prompt_version, taxonomy_version, analyzed_at
		FROM analysis.media_analyses WHERE `+where+` ORDER BY analyzed_at DESC LIMIT 1`, args...).
		Scan(&from, &raw, &prov.Provider, &prov.Model, &prov.PromptVersion, &prov.TaxonomyVersion, &prov.AnalyzedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", res, prov, false, nil
	}
	if err != nil {
		return "", res, prov, false, err
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", res, prov, false, fmt.Errorf("media %s: stored result: %w", from, err)
	}
	return from, res, prov, true, nil
}

func cutErr(s string) string {
	if len(s) > 300 {
		return s[:300]
	}
	return s
}

func nullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// Owner is what a media job needs of the item it belongs to.
type Owner struct {
	// Stored: the item is in the store (false: not ingested yet, or no
	// owner); the rest is zero when it isn't.
	Stored    bool
	CreatedAt time.Time
	Text      string
	// Page is the name of the page it is on ("" when it isn't known).
	Page string
	Tags []textnorm.Span
	// The post's caption track (contract posts), its language and source.
	Captions, CaptionsLang, CaptionsSource string
	// HeldAt is when a comment kept unread (outside the sample) was
	// published; zero when the owner is stored, or not known here.
	HeldAt time.Time
}

// Published is when the owner was published, stored or held (zero: not
// known).
func (o Owner) Published() time.Time {
	if o.Stored {
		return o.CreatedAt
	}
	return o.HeldAt
}

// OwnerContext returns the owner item of a media job (zero values when the
// owner is not stored, but for a held comment's time).
func (s *Store) OwnerContext(ctx context.Context, ownerID string) (Owner, error) {
	items, err := s.ItemsByID(ctx, []string{ownerID})
	if err != nil {
		return Owner{}, fmt.Errorf("owner: %w", err)
	}
	it, ok := items[ownerID]
	if !ok {
		var o Owner
		if err := s.DB.QueryRow(ctx, `SELECT created_at FROM analysis.comment_holds WHERE content_id = $1
			UNION ALL SELECT owner_created_at FROM analysis.media_jobs WHERE owner_content_id = $1 AND owner_created_at IS NOT NULL LIMIT 1`, ownerID).
			Scan(&o.HeldAt); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return Owner{}, fmt.Errorf("owner held: %w", err)
		}
		return o, nil
	}
	o := Owner{Stored: true, CreatedAt: it.CreatedAt, Text: it.Text, Page: it.SourceName, Tags: it.RemoveSpans}
	if err := s.DB.QueryRow(ctx, `SELECT coalesce(captions, ''), coalesce(captions_lang, ''), coalesce(captions_source, '')
		FROM analysis.content_items WHERE created_at = $1 AND content_id = $2`, it.CreatedAt, ownerID).
		Scan(&o.Captions, &o.CaptionsLang, &o.CaptionsSource); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Owner{}, fmt.Errorf("owner captions: %w", err)
	}
	return o, nil
}

// PageName is the name an account's latest post or comment here gives its page;
// "" for an account without any: a commenter's.
func (s *Store) PageName(ctx context.Context, accountID string) (string, error) {
	var name string
	err := s.DB.QueryRow(ctx, `SELECT source_name FROM analysis.content_items WHERE source_id = ANY($1) AND source_name IS NOT NULL
		ORDER BY created_at DESC LIMIT 1`, core.AccountForms(accountID)).Scan(&name)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("page name: %w", err)
	}
	return name, nil
}

// KurdishPosts reads the language of an account's latest analysed posts (at
// most n, of the last 90 days): how many are Kurdish, of how many with a
// language.
func (s *Store) KurdishPosts(ctx context.Context, sourceID string, n int) (kurdish, posts int, err error) {
	err = s.DB.QueryRow(ctx, `SELECT count(*) FILTER (WHERE lang IN ('ckb', 'kmr')), count(*) FROM (
			SELECT lang FROM analysis.analyses
			WHERE is_current AND source_id = $1 AND kind = 'post' AND created_at > now() - interval '90 days'
				AND coalesce(lang, 'none') <> 'none'
			ORDER BY created_at DESC LIMIT $2) p`, sourceID, n).Scan(&kurdish, &posts)
	return kurdish, posts, err
}

// PendingMedia counts media jobs waiting to be analysed, by kind; not the
// pictures in a batch.
func (s *Store) PendingMedia(ctx context.Context) (map[string]int64, error) {
	rows, err := s.DB.Query(ctx, `SELECT kind, count(*) FROM analysis.media_jobs WHERE state = 'pending' AND NOT `+mediaInBatch+` GROUP BY kind`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var k string
		var n int64
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		out[k] = n
	}
	return out, rows.Err()
}

// MediaAtRisk counts files near their deletion.
type MediaAtRisk struct {
	All int64
	// New are those of posts and comments not marked as history, and a
	// followed page's own pictures: what is meant to be read.
	New int64
	// Accounts are the other accounts' own pictures, nearly all commenters'.
	Accounts int64
}

// TTLAtRisk counts pending media jobs within margin of their deletion. A
// picture in a batch isn't at risk.
func (s *Store) TTLAtRisk(ctx context.Context, margin time.Duration) (r MediaAtRisk, err error) {
	const account = "(" + mediaOwn + " = 1 AND NOT page)"
	err = s.DB.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE NOT history AND NOT `+account+`), count(*) FILTER (WHERE `+account+`)
		FROM analysis.media_jobs WHERE state = 'pending'
		AND delete_after < now() + make_interval(secs => $1) AND NOT `+mediaInBatch, margin.Seconds()).Scan(&r.All, &r.New, &r.Accounts)
	return r, err
}

// MarkMediaHistory marks a claimed job as an old post's or comment's file
// and puts it back, due at once and without counting a try: the claims take
// it once no unmarked file is due.
func (s *Store) MarkMediaHistory(ctx context.Context, mediaID string) error {
	_, err := s.DB.Exec(ctx, `UPDATE analysis.media_jobs SET history = true, lease_until = NULL, tries = greatest(tries - 1, 0),
		not_before = now() WHERE media_id = $1`, mediaID)
	return err
}

// MediaAges counts files by whose they are and how old it was: "new posts",
// "old posts", "new comments", "old comments", "posts, date not known",
// "comments, date not known", "accounts and others".
type MediaAges map[string]int64

// MediaDeadlines counts, per platform, the files that are due within
// 12 hours (or past it), and those deleted before their analysis since
// t. Old is what the worker takes for history: published more than after
// before the file was announced (0: nothing is). Read-only.
func (s *Store) MediaDeadlines(ctx context.Context, since time.Time, after time.Duration) (due, lost map[string]MediaAges, err error) {
	rows, err := s.DB.Query(ctx, `WITH f AS (
			SELECT m.platform, m.state = 'pending' AS due, split_part(m.owner_content_id, ':', 2) AS kind,
			       CASE WHEN m.history THEN true
			            WHEN coalesce(i.created_at, h.created_at, m.owner_created_at) IS NULL THEN NULL
			            ELSE $2::float8 > 0 AND coalesce(i.created_at, h.created_at, m.owner_created_at) < m.received_at - make_interval(secs => $2::float8)
			       END AS old
			FROM analysis.media_jobs m
			LEFT JOIN analysis.content_index i ON i.content_id = m.owner_content_id
			LEFT JOIN LATERAL (SELECT created_at FROM analysis.comment_holds WHERE content_id = m.owner_content_id LIMIT 1) h ON true
			WHERE (m.state = 'pending' AND m.delete_after < now() + interval '12 hours' AND NOT `+mediaInBatch+`)
			   OR (m.done_at >= $1 AND (m.state = 'gone' OR (m.state = 'failed' AND m.last_error LIKE '%object not found%'))))
		SELECT platform, due,
		       CASE WHEN kind IS NULL OR kind NOT IN ('post', 'comment') THEN 'accounts and others'
		            WHEN old IS NULL THEN kind || 's, date not known'
		            WHEN old THEN 'old ' || kind || 's' ELSE 'new ' || kind || 's' END,
		       count(*)
		FROM f GROUP BY 1, 2, 3`, since, after.Seconds())
	if err != nil {
		return nil, nil, fmt.Errorf("files near their deadline: %w", err)
	}
	defer rows.Close()
	due, lost = map[string]MediaAges{}, map[string]MediaAges{}
	for rows.Next() {
		var platform, group string
		var isDue bool
		var n int64
		if err := rows.Scan(&platform, &isDue, &group, &n); err != nil {
			return nil, nil, err
		}
		m := lost
		if isDue {
			m = due
		}
		if m[platform] == nil {
			m[platform] = MediaAges{}
		}
		m[platform][group] = n
	}
	return due, lost, rows.Err()
}

// ReleaseMedia returns a claimed job to the queue without counting a try.
func (s *Store) ReleaseMedia(ctx context.Context, mediaID string, delay time.Duration) error {
	_, err := s.DB.Exec(ctx, `UPDATE analysis.media_jobs SET lease_until = NULL, tries = greatest(tries - 1, 0),
		not_before = now() + make_interval(secs => $2) WHERE media_id = $1`, mediaID, delay.Seconds())
	return err
}

// HoldMediaForOwner puts a job back to wait for its owner item, without
// counting a try: it is due again at until, or sooner when WakeMediaOf
// finds the item stored. If the item was stored since the worker looked,
// the job is due at once.
func (s *Store) HoldMediaForOwner(ctx context.Context, mediaID, ownerID string, until time.Time) error {
	_, err := s.DB.Exec(ctx, `UPDATE analysis.media_jobs SET lease_until = NULL, tries = greatest(tries - 1, 0),
		not_before = CASE WHEN EXISTS (SELECT 1 FROM analysis.content_index WHERE content_id = $2) THEN now() ELSE $3 END
		WHERE media_id = $1`, mediaID, ownerID, until)
	return err
}

// HoldMediaForAccount puts an account's own picture back until then, without
// counting a try. If the account's first item was stored since the worker
// looked, the picture is due at once, as a page's.
func (s *Store) HoldMediaForAccount(ctx context.Context, mediaID, accountID string, wait time.Duration) error {
	_, err := s.DB.Exec(ctx, `
		WITH a AS (SELECT EXISTS (SELECT 1 FROM analysis.content_items WHERE source_id = ANY($2)) AS source)
		UPDATE analysis.media_jobs SET lease_until = NULL, tries = greatest(tries - 1, 0), page = page OR ($4 AND a.source),
			not_before = CASE WHEN a.source THEN now() ELSE now() + make_interval(secs => $3) END
		FROM a WHERE media_id = $1`, mediaID, core.AccountForms(accountID), wait.Seconds(), s.PagesFirst)
	return err
}

// WakePageMedia marks the waiting profile pictures and banners of these
// accounts as a page's (media_jobs.page) and makes them due now: called once
// an item of the accounts is stored, with PagesFirst. A picture marked before
// is left as it is, so one that waits for the budget isn't woken by each new
// post. One that somebody else holds is left to the account's next item: two
// who mark the same pictures at once would else wait for each other
// (analysis.ingest.comment_workers). It returns how many it marked.
func (s *Store) WakePageMedia(ctx context.Context, accountIDs []string) (int64, error) {
	if !s.PagesFirst || len(accountIDs) == 0 {
		return 0, nil
	}
	var ids []string
	for _, id := range accountIDs {
		ids = append(ids, core.AccountForms(id)...)
	}
	tag, err := s.DB.Exec(ctx, `UPDATE analysis.media_jobs SET page = true, not_before = least(not_before, now())
		WHERE media_id IN (SELECT media_id FROM analysis.media_jobs WHERE owner_content_id = ANY($1) AND state = 'pending'
			AND NOT page AND `+mediaOwn+` = 1 FOR UPDATE SKIP LOCKED)`, ids)
	return tag.RowsAffected(), err
}

// IsSource reports whether an account (page, channel) is the source of any
// stored item: its posts are collected, so it is monitored. A commenter's
// account never is (a comment's source is the post's account). A Facebook
// account is looked up under both forms of its ID (core.AccountForms): its
// posts come through the contract, its pictures through fbs's own topic.
func (s *Store) IsSource(ctx context.Context, sourceID string) (bool, error) {
	if sourceID == "" {
		return false, nil
	}
	var ok bool
	err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.content_items WHERE source_id = ANY($1))`, core.AccountForms(sourceID)).Scan(&ok)
	return ok, err
}

// WakeCommentMedia makes the comments' files that wait (for their comment,
// for budget or for speech-to-text) due now, so each is looked at again:
// since 13 Nov a file whose comment is outside the comment sample no
// longer waits for it (it is never stored). It returns how many it woke.
func (s *Store) WakeCommentMedia(ctx context.Context) (int64, error) {
	tag, err := s.DB.Exec(ctx, `UPDATE analysis.media_jobs SET not_before = now()
		WHERE state = 'pending' AND not_before > now() AND (lease_until IS NULL OR lease_until < now())
		  AND owner_content_id LIKE '%:comment:%'`)
	return tag.RowsAffected(), err
}

// WakeMediaOf makes the waiting jobs of these owner items due now: called
// once the items are stored, so files held for their post go ahead with it.
// One that somebody else holds comes back on its own. It returns how many jobs
// it woke.
func (s *Store) WakeMediaOf(ctx context.Context, ownerIDs []string) (int64, error) {
	if len(ownerIDs) == 0 {
		return 0, nil
	}
	tag, err := s.DB.Exec(ctx, `UPDATE analysis.media_jobs SET not_before = now()
		WHERE media_id IN (SELECT media_id FROM analysis.media_jobs WHERE owner_content_id = ANY($1) AND state = 'pending'
			AND not_before > now() AND lease_until IS NULL FOR UPDATE SKIP LOCKED)`, ownerIDs)
	return tag.RowsAffected(), err
}

// CommentNotChosen is why a picture on a comment was acknowledged without
// being read: its comment isn't chosen for reading (analysis.media.
// chosen_comments, the owner's D-217).
const CommentNotChosen = "policy:comment_not_chosen"

// wakeChosen makes the pictures of comments stored just now, so chosen for
// reading, due: those waiting for it, and those acknowledged as not chosen
// whose deadline is still ahead. Their file may be deleted already; the worker
// finds out. One that somebody else holds comes back on its own.
func (s *Store) wakeChosen(ctx context.Context, commentIDs []string) (int64, error) {
	tag, err := s.DB.Exec(ctx, `UPDATE analysis.media_jobs SET state = 'pending', not_before = now(), done_at = NULL,
			tries = CASE WHEN state = 'pending' THEN tries ELSE 0 END
		WHERE media_id IN (SELECT media_id FROM analysis.media_jobs WHERE owner_content_id = ANY($1)
			AND (state = 'pending' AND not_before > now() AND lease_until IS NULL
				OR state = 'skipped' AND last_error = $2 AND (delete_after IS NULL OR delete_after > now()))
			FOR UPDATE SKIP LOCKED)`, commentIDs, CommentNotChosen)
	return tag.RowsAffected(), err
}

// MediaRetryFilter selects failed media files to try again.
type MediaRetryFilter struct {
	// Reason is text the failure's error contains ("transcribe").
	Reason, Platform string
	FailedSince      time.Time
	// MinLeft: only files whose deadline is at least this far away (or that
	// have none), so they are tried before the collector deletes them.
	MinLeft time.Duration
}

// MediaRetry counts what RetryFailedMedia found and did.
type MediaRetry struct {
	Matched, InTime, Retried int64
}

// RetryFailedMedia puts failed media files back in the queue, from their
// first try, when apply is set; otherwise it only counts them. The last
// error is kept for the record until a new try replaces it.
func (s *Store) RetryFailedMedia(ctx context.Context, f MediaRetryFilter, apply bool) (MediaRetry, error) {
	var r MediaRetry
	where := `state = 'failed' AND done_at >= $1 AND strpos(coalesce(last_error, ''), $2) > 0 AND ($3 = '' OR platform = $3)`
	inTime := `(delete_after IS NULL OR delete_after > now() + make_interval(secs => $4))`
	if err := s.DB.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE `+inTime+`) FROM analysis.media_jobs WHERE `+where,
		f.FailedSince, f.Reason, f.Platform, f.MinLeft.Seconds()).Scan(&r.Matched, &r.InTime); err != nil {
		return r, err
	}
	if !apply {
		return r, nil
	}
	tag, err := s.DB.Exec(ctx, `UPDATE analysis.media_jobs SET state = 'pending', tries = 0, not_before = now(), lease_until = NULL,
		done_at = NULL WHERE `+where+` AND `+inTime, f.FailedSince, f.Reason, f.Platform, f.MinLeft.Seconds())
	if err != nil {
		return r, err
	}
	r.Retried = tag.RowsAffected()
	return r, nil
}
