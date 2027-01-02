package store

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// PostMedia is what the AI read in one picture or video of a post. Without a
// MediaID it stands for the captions the platform gave with the post.
type PostMedia struct {
	MediaID string
	// Kind and Role are the file's (core.MediaJob).
	Kind, Role                   string
	Description, Writing, Speech string
}

// PostsMedia is what was read so far in the pictures and videos of these
// posts, by post: those announced first come first. A post without any isn't
// in it.
func (s *Store) PostsMedia(ctx context.Context, postIDs []string) (map[string][]PostMedia, error) {
	out := map[string][]PostMedia{}
	if len(postIDs) == 0 {
		return out, nil
	}
	rows, err := s.DB.Query(ctx, `
		SELECT post, media_id, kind, role, description, writing, speech FROM (
			SELECT m.owner_content_id AS post, m.media_id, m.kind, coalesce(j.role, '') AS role, coalesce(m.description, '') AS description,
				coalesce(m.text_in_image, '') AS writing, coalesce(m.transcript, '') AS speech, j.received_at
			FROM analysis.media_analyses m LEFT JOIN analysis.media_jobs j ON j.media_id = m.media_id
			WHERE m.owner_content_id = ANY($1)
			UNION ALL
			SELECT i.content_id, '', '', '', '', '', c.captions, NULL
			FROM analysis.content_index i JOIN analysis.content_items c ON c.created_at = i.created_at AND c.content_id = i.content_id
			WHERE i.content_id = ANY($1) AND c.captions <> ''
		) f ORDER BY post, received_at NULLS LAST, media_id`, postIDs)
	if err != nil {
		return nil, err
	}
	var post string
	var m PostMedia
	_, err = pgx.ForEachRow(rows, []any{&post, &m.MediaID, &m.Kind, &m.Role, &m.Description, &m.Writing, &m.Speech}, func() error {
		out[post] = append(out[post], m)
		return nil
	})
	return out, err
}
