-- +goose Up
-- Who comments on whose posts (owner D-101, L5a; docs/master/location-plan.md
-- section 5): the comment network that the audience mix (L5b) and the
-- estimated locations (L4) are worked out from. Counts only: nothing of a
-- comment but its account pair and day.

-- Accounts get a number, so the rows below stay small. An erased account's
-- number goes with its rows.
CREATE TABLE analysis.account_numbers (
    num        integer GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    account_id text NOT NULL UNIQUE
);

-- One row per comment (or reply), whether stored and read or not: the
-- post's account (owner) and the commenter, on the Iraq day it was
-- published. comment_key is a 64-bit hash of the comment's ID, so a
-- comment read again counts once. Kept analysis.audience.keep_days, then
-- rolled into audience_monthly.
CREATE TABLE analysis.audience_comments (
    comment_key bigint PRIMARY KEY,
    day         date NOT NULL,
    owner       integer NOT NULL,
    commenter   integer NOT NULL
);
CREATE INDEX audience_comments_owner_idx ON analysis.audience_comments (owner, day);
CREATE INDEX audience_comments_commenter_idx ON analysis.audience_comments (commenter);
-- Rows arrive roughly in day order: a small range index finds the old ones.
CREATE INDEX audience_comments_day_idx ON analysis.audience_comments USING brin (day);

-- The comments of each month, per post's account and commenter, once their
-- rows are older than keep_days (nothing is thrown away: the owner's "keep
-- all data").
CREATE TABLE analysis.audience_monthly (
    owner     integer NOT NULL,
    month     date NOT NULL,
    commenter integer NOT NULL,
    comments  integer NOT NULL,
    PRIMARY KEY (owner, month, commenter)
);
CREATE INDEX audience_monthly_commenter_idx ON analysis.audience_monthly (commenter);

-- +goose Down
DROP TABLE analysis.audience_monthly;
DROP TABLE analysis.audience_comments;
DROP TABLE analysis.account_numbers;
