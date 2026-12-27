-- +goose Up
-- Reading older comments when the share of comments that are read goes up
-- (docs/design/comments-kept.md): how far the search for them in ClickHouse has
-- come, for each share and each day it goes back to. It goes from this month to
-- older ones and in each by platform and ID, so what was looked through needn't
-- be again. looked: comments of the sample; known: read before; missing: gone
-- from ClickHouse in between; read: handed to the reading. Addition only.
CREATE TABLE IF NOT EXISTS analysis.comment_read_back (
    share     double precision NOT NULL,
    since     date NOT NULL,
    month     date NOT NULL,
    platform  text NOT NULL DEFAULT '',
    after_id  text NOT NULL DEFAULT '',
    looked    bigint NOT NULL DEFAULT 0,
    known     bigint NOT NULL DEFAULT 0,
    missing   bigint NOT NULL DEFAULT 0,
    read      bigint NOT NULL DEFAULT 0,
    began_at  timestamptz NOT NULL DEFAULT now(),
    done_at   timestamptz,
    PRIMARY KEY (share, since)
);

-- +goose Down
DROP TABLE IF EXISTS analysis.comment_read_back;
