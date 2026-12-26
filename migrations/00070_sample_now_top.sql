-- +goose Up
-- A comment of the sample that climbs into its post's top comments after it
-- was read goes out once more with the reason top (contracts v1.19.1), when
-- its post is ranked. Those that climbed before this version: their posts go
-- on the ranking job's list once. Nothing is read again.
INSERT INTO analysis.comment_rank_todo (post_id)
SELECT DISTINCT r.post_id
FROM analysis.content_items c
JOIN analysis.comment_ranks r ON r.content_id = c.content_id AND r.score > 0
JOIN analysis.content_index i ON i.content_id = c.content_id AND i.state = 'analyzed'
WHERE c.read_reason = 'sample'
ON CONFLICT (post_id) DO NOTHING;

-- +goose Down
-- Nothing to undo: ranking a post again changes nothing by itself.
SELECT 1;
