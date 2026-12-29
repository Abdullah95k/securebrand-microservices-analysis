-- +goose Up
-- Old posts whose top comments wait unread because the analysis queue is full
-- (analysis.backpressure.hold_old_top, 29 Dec 2026). The comments stay where
-- they are held; the posts are ranked again once there is room. Additions only.
CREATE TABLE IF NOT EXISTS analysis.comment_rank_later (
    post_id text PRIMARY KEY,
    since   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS comment_rank_later_since_idx ON analysis.comment_rank_later (since);

-- +goose Down
DROP TABLE IF EXISTS analysis.comment_rank_later;
