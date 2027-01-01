-- +goose Up
-- Reading the accounts' newest records from the platform's ClickHouse once
-- more for what they state about where they are (analysis.location.reread,
-- docs/runbooks/analysis.md "Account location (D-101)"): how far each such
-- reading has come, by platform and account ID. accounts: looked at; stated:
-- of them, with something stated; stored: of them, newer than what was here or
-- the same record again; unreadable: of them, with a record that can't be
-- read. after_id is emptied at the end. Addition only.
CREATE TABLE IF NOT EXISTS analysis.location_rereads (
    run        int PRIMARY KEY,
    platform   text NOT NULL DEFAULT '',
    after_id   text NOT NULL DEFAULT '',
    accounts   bigint NOT NULL DEFAULT 0,
    stated     bigint NOT NULL DEFAULT 0,
    stored     bigint NOT NULL DEFAULT 0,
    unreadable bigint NOT NULL DEFAULT 0,
    began_at   timestamptz NOT NULL DEFAULT now(),
    done_at    timestamptz
);

-- +goose Down
DROP TABLE IF EXISTS analysis.location_rereads;
