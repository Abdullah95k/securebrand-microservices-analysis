-- +goose Up
-- Every comment's language or dialect, from the local detector (owner
-- D-101, L2b; docs/master/location-plan.md section 4): a label from the
-- comment's text at ingest, never the text. Off by default
-- (analysis.dialect.enabled).

-- The label values by number (internal/dialect's codes): a number is never
-- changed or reused. 0 is a text with no words to tell (emoji, a link).
CREATE TABLE analysis.language_values (
    code  smallint PRIMARY KEY,
    value text NOT NULL UNIQUE
);
INSERT INTO analysis.language_values (code, value) VALUES
    (0, ''), (1, 'iraqi'), (2, 'gulf'), (3, 'levantine'), (4, 'egyptian'), (5, 'msa'), (6, 'other_arabic'),
    (7, 'ar'), (8, 'ckb'), (9, 'kmr'), (10, 'fa'), (11, 'tr'), (12, 'en'), (13, 'other');

-- Each comment's label in the comment network (00038). NULL: not labelled
-- (the detector was off, or the row came before it). Adding a column
-- without a default rewrites nothing.
ALTER TABLE analysis.audience_comments ADD COLUMN lang smallint;

-- The labels of the rows rolled into audience_monthly, per commenter,
-- month and label (nothing is thrown away: the owner's "keep all data").
CREATE TABLE analysis.audience_languages_monthly (
    commenter integer NOT NULL,
    month     date NOT NULL,
    lang      smallint NOT NULL,
    comments  integer NOT NULL,
    PRIMARY KEY (commenter, month, lang)
);

-- +goose Down
DROP TABLE analysis.audience_languages_monthly;
ALTER TABLE analysis.audience_comments DROP COLUMN lang;
DROP TABLE analysis.language_values;
