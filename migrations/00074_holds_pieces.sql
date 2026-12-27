-- +goose Up
-- Comments set aside in pieces that can go whole (the owner, 27 Dec 2026:
-- one that doesn't go to the AI is deleted here once ClickHouse has it;
-- docs/design/comments-kept.md). piece is when the piece of
-- analysis.comment_holds a row is in starts; '-infinity' for a row that came
-- before the table was put in pieces. That is a job's work
-- (analysis.comments.pieces, off by default): here only the column comes. Its
-- default is a constant, so no row is rewritten. Additions only.
ALTER TABLE analysis.comment_holds ADD COLUMN IF NOT EXISTS piece timestamptz NOT NULL DEFAULT '-infinity';

-- +goose Down
-- A table in pieces becomes one table again first.
-- +goose StatementBegin
DO $$ BEGIN
    IF (SELECT relkind = 'p' FROM pg_class WHERE oid = 'analysis.comment_holds'::regclass) THEN
        ALTER TABLE analysis.comment_holds RENAME TO comment_holds_pieces;
        CREATE TABLE analysis.comment_holds (LIKE analysis.comment_holds_pieces INCLUDING DEFAULTS);
        INSERT INTO analysis.comment_holds SELECT DISTINCT ON (content_id) * FROM analysis.comment_holds_pieces
            ORDER BY content_id, version DESC, observed_at DESC, piece DESC;
        DROP TABLE analysis.comment_holds_pieces;
        ALTER TABLE analysis.comment_holds ADD CONSTRAINT comment_holds_pkey PRIMARY KEY (content_id);
        CREATE INDEX comment_holds_author_idx ON analysis.comment_holds (author_key) WHERE author_key IS NOT NULL;
        CREATE INDEX comment_holds_source_idx ON analysis.comment_holds (source_id);
        CREATE INDEX comment_holds_created_idx ON analysis.comment_holds (created_at);
        CREATE INDEX comment_holds_left_out_idx ON analysis.comment_holds (platform, created_at DESC) WHERE left_out AND read_at IS NULL;
    END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE analysis.comment_holds DROP COLUMN IF EXISTS piece;
