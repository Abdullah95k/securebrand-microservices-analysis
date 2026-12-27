package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// SampledText is a stored text and where it comes from.
type SampledText struct {
	ContentID string
	SourceID  string
	Kind      string
	ThreadID  string // a comment's post
	Text      string
	Spans     []textnorm.Span // tagged people's names in Text
	// Picture is the text the AI read in one of the post's pictures.
	Picture string
}

// SamplePictures gives up to n posts with the text in one of their pictures,
// both of at least letters letters; the same ones each time.
func (s *Store) SamplePictures(ctx context.Context, n, letters int) ([]SampledText, error) {
	return s.sampledTexts(ctx, `SELECT c.content_id, c.source_id, c.kind, '', c.text, coalesce(c.tag_spans, '{}'), m.text_in_image
		FROM (SELECT media_id, owner_content_id, text_in_image FROM analysis.media_analyses
			WHERE char_length(text_in_image) >= $2 ORDER BY md5(media_id) LIMIT $1) m
		JOIN analysis.content_index i ON i.content_id = m.owner_content_id
		JOIN analysis.content_items c ON c.created_at = i.created_at AND c.content_id = i.content_id
		WHERE c.kind = '`+core.KindPost+`' AND c.status = 'visible' AND char_length(c.text) >= $2
		ORDER BY md5(m.media_id)`, n, letters)
}

// SampleItems gives the posts and comments of at least letters letters on
// some pages of the table, about n rows' worth of them, in no order of time;
// the same ones each time while the table stays as it is.
func (s *Store) SampleItems(ctx context.Context, n, letters int) ([]SampledText, error) {
	var percent float64
	if err := s.DB.QueryRow(ctx, `SELECT CASE WHEN sum(reltuples) > 0 THEN least(100, 100.0 * $1::int / sum(reltuples)) ELSE 100 END::float8
		FROM pg_class WHERE reltuples > 0 AND oid IN (SELECT relid FROM pg_partition_tree('analysis.content_items') WHERE isleaf)`, n).Scan(&percent); err != nil {
		return nil, fmt.Errorf("sample: %w", err)
	}
	return s.sampledTexts(ctx, `SELECT content_id, source_id, kind, coalesce(thread_id, ''), text, coalesce(tag_spans, '{}'), ''
		FROM analysis.content_items TABLESAMPLE SYSTEM ($1) REPEATABLE (1)
		WHERE status = 'visible' AND char_length(text) >= $2 ORDER BY md5(content_id)`, percent, letters)
}

// PostTexts gives the posts of these IDs that have at least letters letters.
func (s *Store) PostTexts(ctx context.Context, ids []string, letters int) ([]SampledText, error) {
	return s.sampledTexts(ctx, `SELECT c.content_id, c.source_id, c.kind, '', c.text, coalesce(c.tag_spans, '{}'), ''
		FROM analysis.content_index i JOIN analysis.content_items c ON c.created_at = i.created_at AND c.content_id = i.content_id
		WHERE i.content_id = ANY($1) AND c.kind = '`+core.KindPost+`' AND c.status = 'visible' AND char_length(c.text) >= $2
		ORDER BY c.content_id`, ids, letters)
}

func (s *Store) sampledTexts(ctx context.Context, q string, args ...any) ([]SampledText, error) {
	rows, err := s.DB.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("sample: %w", err)
	}
	var out []SampledText
	var t SampledText
	var spans []int32
	if _, err := pgx.ForEachRow(rows, []any{&t.ContentID, &t.SourceID, &t.Kind, &t.ThreadID, &t.Text, &spans, &t.Picture}, func() error {
		t.Spans = textnorm.IntsToSpans(spans)
		out = append(out, t)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("sample: %w", err)
	}
	return out, nil
}
