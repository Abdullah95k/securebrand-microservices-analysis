package archive

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/ClickHouse/clickhouse-go/v2"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"
)

// ErrNoRight: the login may not read the table.
var ErrNoRight = errors.New("the ClickHouse login may not read the table")

// accessDenied is ClickHouse's own number for it.
const accessDenied = 497

// AccountPage is how far a call of Accounts came.
type AccountPage struct {
	Accounts   int
	Unreadable int    // of them, with a record that can't be read
	Last       string // the last ID; "" when there are no more accounts
}

// Accounts gives each of up to n accounts of a platform (by its code) after an
// ID, in the order of the table: its newest whole record, or the newest partial
// one (envelope.partial) when it has no whole one. Its version is the newest
// of either kind: a whole record still says how the account is while only
// partial ones came after it. Fewer than n: the platform has no more. It reads
// at most rows (else ErrTooManyRows, and the page counts for nothing) and adds
// what it read to read. ErrNoRight: the login may not.
func (d *DB) Accounts(ctx context.Context, platform, after string, n int, rows uint64, read *atomic.Uint64, each func(*contentv1.Account) error) (AccountPage, error) {
	var p AccountPage
	// Grouping in the table's order ends the reading with the n-th account.
	// Small blocks: a record is long, and each part of the table gives one.
	in := clickhouse.Settings{"optimize_aggregation_in_order": 1, "optimize_read_in_order": 1, "max_block_size": 8192, "read_in_order_use_buffering": 0}
	res, err := d.Conn.Query(d.Query(ctx, max(rows, 1), read, in), `SELECT id, v, r.1, r.2 FROM (
			SELECT platform, id, toInt64(max(version)) AS v, argMax(tuple(event, event_proto), (NOT partial, version, event_id)) AS r
			FROM accounts WHERE platform = ? AND id > ? GROUP BY platform, id ORDER BY platform, id LIMIT ?)`, platform, after, n)
	if err != nil {
		return p, accountsError(err)
	}
	defer func() { _ = res.Close() }()
	last := ""
	for res.Next() {
		var js, pb string
		var version int64
		if err := res.Scan(&last, &version, &js, &pb); err != nil {
			return p, fmt.Errorf("clickhouse: accounts: %w", err)
		}
		p.Accounts++
		m, ok := storedAccount(js, pb)
		if !ok {
			p.Unreadable++
			continue
		}
		m.Envelope.Version = version
		if err := each(m); err != nil {
			return p, err
		}
	}
	if err := res.Err(); err != nil {
		return p, accountsError(err)
	}
	if p.Accounts == n {
		p.Last = last
	}
	return p, nil
}

func accountsError(err error) error {
	var x *clickhouse.Exception
	if errors.As(err, &x) && x.Code == accessDenied {
		return fmt.Errorf("%w: accounts", ErrNoRight) // not its text: it names the login
	}
	return tooMany("accounts", err)
}

// storedAccount reads an account's record as the platform's writer keeps it
// (storedItem). What fails isn't said: an error can quote the record.
func storedAccount(js, pb string) (*contentv1.Account, bool) {
	var m contentv1.Account
	var err error
	if pb != "" {
		err = proto.Unmarshal([]byte(pb), &m)
	} else {
		err = protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal([]byte(js), &m)
	}
	return &m, err == nil && m.GetEnvelope().GetId() != ""
}
