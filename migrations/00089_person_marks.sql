-- +goose Up
-- What a person says of comments, to measure every model against it ("sb-analysis
-- marks"; the owner's D-172). The comments are a run of model_trial_texts, so
-- other models read the same ones, and an erased one takes its marks along.
--
-- Why a comment was drawn: '' (any other run), plain (by chance), or by its
-- wording as one that models may read differently (marks.Hard).
ALTER TABLE analysis.model_trial_texts ADD COLUMN why text NOT NULL DEFAULT '';

CREATE TABLE analysis.person_marks (
    run         text NOT NULL,
    content_id  text NOT NULL,
    again       boolean NOT NULL, -- the second time the page showed it
    mood        text NOT NULL CHECK (mood IN ('positive', 'negative', 'neutral', 'unclear')),
    advertising boolean NOT NULL,
    spam        boolean NOT NULL,
    insult      boolean NOT NULL,
    marked_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (run, content_id, again),
    FOREIGN KEY (run, content_id) REFERENCES analysis.model_trial_texts (run, content_id) ON DELETE CASCADE
);

-- +goose Down
DROP TABLE analysis.person_marks;
ALTER TABLE analysis.model_trial_texts DROP COLUMN why;
