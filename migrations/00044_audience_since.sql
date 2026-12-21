-- +goose Up
-- When the comment network (analysis.audience_comments) started recording
-- (owner D-102: the client sources report averages comments only over the
-- whole days after it). The ingest role sets it with its first comment
-- network rows, and never changes it. A network turned on before this
-- table existed starts counting from then: later than it really started,
-- so the report undercounts the days covered, never overcounts them.
CREATE TABLE analysis.audience_since (
    id    boolean PRIMARY KEY DEFAULT true CHECK (id),
    since timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE analysis.audience_since;
