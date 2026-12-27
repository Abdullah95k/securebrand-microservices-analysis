package store

import (
	"context"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// Commenter is what is known here of the account a profile picture belongs
// to, to choose whose picture is checked for faces first (analysis.faces.
// avatar_first). It is asked for one picture at a time and stored nowhere.
type Commenter struct {
	// Named: a person was named, by hand, in a picture of this account's own,
	// or was made from this account.
	Named bool
	// Followed: the account is in a client's list (the portal's or ours),
	// whether the lists are applied or only counted.
	Followed bool
	// Comments it wrote, read or held, and the pages they are on; both
	// counted up to the most asked for. When held comments leave
	// (Store.HoldsGo), those of the comment network count.
	Comments, Pages int
}

// Commenter looks an account up. On Facebook the ID of most commenters is a
// code that changes (codePrefix), so the comments of the codes with the same
// handle count too, as far as their accounts are stored.
func (s *Store) Commenter(ctx context.Context, accountID string, most int) (Commenter, error) {
	var c Commenter
	if accountID == "" {
		return c, nil
	}
	err := s.DB.QueryRow(ctx, `
		WITH ids AS MATERIALIZED (
			SELECT unnest($1::text[]) AS id
			UNION
			(SELECT q.account_id FROM analysis.accounts p
				JOIN analysis.accounts q ON q.platform = p.platform AND lower(q.handle) = lower(p.handle)
				WHERE p.account_id = ANY($1) AND p.account_id LIKE $3 AND p.handle <> '' LIMIT 100))
		SELECT
			EXISTS (SELECT 1 FROM analysis.face_media m JOIN analysis.faces f ON f.sha256 = m.sha256
				WHERE m.source_id = ANY(ARRAY(SELECT id FROM ids)) AND m.owner_content_id = m.source_id
				  AND f.person_id IS NOT NULL AND f.match = 'linked')
				OR EXISTS (SELECT 1 FROM analysis.persons WHERE account_id = ANY(ARRAY(SELECT id FROM ids))),
			EXISTS (SELECT 1 FROM analysis.portal_sources WHERE account_id = ANY(ARRAY(SELECT id FROM ids)) AND removed_at IS NULL)
				OR EXISTS (SELECT 1 FROM analysis.client_sources WHERE source_id = ANY(ARRAY(SELECT id FROM ids))),
			greatest(w.comments, n.comments), greatest(w.pages, n.pages)
		FROM (SELECT count(*) AS comments, count(DISTINCT page) AS pages FROM (
			(SELECT source_id AS page FROM analysis.content_items
				WHERE author_key = ANY(ARRAY(SELECT convert_to(id, 'UTF8') FROM ids)) AND kind <> 'post' LIMIT $2)
			UNION ALL
			(SELECT source_id FROM analysis.comment_holds
				WHERE author_key = ANY(ARRAY(SELECT convert_to(id, 'UTF8') FROM ids)) AND read_at IS NULL LIMIT $2)) x) w,
		(SELECT count(*) AS comments, count(DISTINCT owner) AS pages FROM (
			SELECT c.owner FROM analysis.account_numbers a JOIN analysis.audience_comments c ON c.commenter = a.num
			WHERE $4 AND a.account_id = ANY(ARRAY(SELECT id FROM ids)) LIMIT $2) x) n`,
		core.AccountForms(accountID), max(most, 1), codePrefix+"%", s.HoldsGo && s.AudienceEdges).Scan(&c.Named, &c.Followed, &c.Comments, &c.Pages)
	c.Comments = min(c.Comments, max(most, 1))
	return c, err
}

// HasFace reports whether a face was kept of a media item's file.
func (s *Store) HasFace(ctx context.Context, mediaID string) (bool, error) {
	var ok bool
	err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM analysis.face_media m JOIN analysis.faces f ON f.sha256 = m.sha256
		WHERE m.media_id = $1)`, mediaID).Scan(&ok)
	return ok, err
}
