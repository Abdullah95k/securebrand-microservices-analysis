package archive

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"
)

// accountsTable is the platform's (its migration 0001), with the columns read.
const accountsTable = `CREATE TABLE %[1]s.accounts (event_id String, platform LowCardinality(String), id String, version Int64, partial Bool,
	observed_at DateTime64(6, 'UTC'), event String CODEC(ZSTD(3)), event_proto String CODEC(ZSTD(3)))
	ENGINE = ReplacingMergeTree PARTITION BY toYYYYMM(observed_at) ORDER BY (platform, id, version, event_id)`

// TestAccounts: each account comes once, with its newest whole record, else the
// newest partial one, page by page.
func TestAccounts(t *testing.T) {
	admin, db := testDB(t)
	db.Limits = LiveLimits
	ctx := context.Background()
	var read atomic.Uint64
	none := func(*contentv1.Account) error { return nil }
	if _, err := db.Accounts(ctx, "fb", "", 10, 1000, &read, none); err == nil || errors.Is(err, ErrNoRight) {
		t.Errorf("no such table: %v", err)
	}
	admin(accountsTable)
	day := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	put := func(id string, version int64, at time.Time, partial, asBytes bool, bio string) {
		t.Helper()
		m := &contentv1.Account{Envelope: &contentv1.Envelope{EventId: fmt.Sprint(id, version), Id: id, Platform: id[:2], Kind: "account", Version: version,
			ObservedAt: timestamppb.New(at), Partial: partial}, Bio: &contentv1.Text{Text: bio}}
		js, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		pb := ""
		if asBytes {
			b, err := proto.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			js, pb = []byte("{}"), string(b)
		}
		admin(`INSERT INTO %[1]s.accounts VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, m.Envelope.EventId, m.Envelope.Platform, id, version, partial, at, string(js), pb)
	}
	put("fb:account:1", 1, day.AddDate(0, -1, 0), false, false, "قديم")
	put("fb:account:1", 2, day, false, false, "جديد")
	put("fb:account:1", 3, day, true, false, "") // only a count changed
	put("fb:account:2", 1, day, true, false, "اول")
	put("fb:account:2", 2, day, true, true, "ثان") // never a whole one
	put("fb:account:3", 1, day, false, true, "ثالث")
	put("ig:account:1", 1, day, false, false, "انستا")
	admin(`INSERT INTO %[1]s.accounts VALUES ('x', 'fb', 'fb:account:4', 1, false, ?, '{"bio": ', '')`, day)
	admin(`INSERT INTO %[1]s.accounts VALUES ('y', 'fb', 'fb:account:5', 1, false, ?, '{}', '')`, day) // no envelope

	var got []string
	each := func(m *contentv1.Account) error {
		got = append(got, fmt.Sprintf("%s %d %s", m.GetEnvelope().GetId(), m.GetEnvelope().GetVersion(), m.GetBio().GetText()))
		return nil
	}
	after, pages, unreadable := "", 0, 0
	for {
		p, err := db.Accounts(ctx, "fb", after, 2, 1000, &read, each)
		if err != nil {
			t.Fatal(err)
		}
		pages, unreadable = pages+1, unreadable+p.Unreadable
		if after = p.Last; after == "" {
			break
		}
	}
	if want := []string{"fb:account:1 3 جديد", "fb:account:2 2 ثان", "fb:account:3 1 ثالث"}; !slices.Equal(got, want) || pages != 3 || unreadable != 2 {
		t.Errorf("%d pages, %d unreadable:\n got %q\nwant %q", pages, unreadable, got, want)
	}
	if read.Load() == 0 {
		t.Error("the rows read weren't counted")
	}
	if _, err := db.Accounts(ctx, "fb", "", 2, 1, &read, none); !errors.Is(err, ErrTooManyRows) {
		t.Errorf("read past the limit: %v", err)
	}
	stop := errors.New("stop")
	if _, err := db.Accounts(ctx, "fb", "", 2, 1000, &read, func(*contentv1.Account) error { return stop }); !errors.Is(err, stop) {
		t.Errorf("went on: %v", err)
	}
}

// TestAccountsReadsInOrder: a page of a large table reads that page, not the
// table.
func TestAccountsReadsInOrder(t *testing.T) {
	admin, db := testDB(t)
	admin(accountsTable)
	const n = 200_000
	admin(`INSERT INTO %[1]s.accounts SELECT toString(number), 'tt', concat('tt:account:', leftPad(toString(number), 9, '0')), 1, false, '2026-12-27 00:00:00',
		concat('{"envelope":{"id":"tt:account:', leftPad(toString(number), 9, '0'), '"}}'), '' FROM numbers(?)`, n)
	var read atomic.Uint64
	seen := 0
	p, err := db.Accounts(context.Background(), "tt", "tt:account:000100000", 10_000, n, &read, func(*contentv1.Account) error { seen++; return nil })
	if err != nil || seen != 10_000 || p.Last != "tt:account:000110000" {
		t.Fatalf("%d seen, %+v, %v", seen, p, err)
	}
	if got := read.Load(); got > 60_000 {
		t.Errorf("%d rows read for a page of 10,000", got)
	} else {
		t.Logf("%d rows read", got)
	}
}

// TestAccountsNoRight: without the right the error says so, and doesn't name
// the login.
func TestAccountsNoRight(t *testing.T) {
	admin, db := testDB(t)
	admin(accountsTable)
	var user string
	if err := db.Conn.QueryRow(context.Background(), "SELECT currentUser()").Scan(&user); err != nil {
		t.Fatal(err)
	}
	admin("REVOKE SELECT ON %[1]s.* FROM " + user)
	admin("GRANT SELECT ON %[1]s.comments TO " + user)
	var read atomic.Uint64
	_, err := db.Accounts(context.Background(), "tt", "", 10, 1000, &read, func(*contentv1.Account) error { return nil })
	if !errors.Is(err, ErrNoRight) || err.Error() != "the ClickHouse login may not read the table: accounts" {
		t.Errorf("%v", err)
	}
}
