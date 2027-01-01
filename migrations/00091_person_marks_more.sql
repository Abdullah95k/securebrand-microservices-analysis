-- +goose Up
-- Three more questions to the person who marks comments (00089): hate against
-- a group, sarcasm, and whether the comment names someone or something. NULL:
-- not asked (the first page had none of them), or left open.
ALTER TABLE analysis.person_marks
    ADD COLUMN hate boolean,
    ADD COLUMN sarcasm boolean,
    ADD COLUMN names boolean;

-- +goose Down
ALTER TABLE analysis.person_marks DROP COLUMN hate, DROP COLUMN sarcasm, DROP COLUMN names;
