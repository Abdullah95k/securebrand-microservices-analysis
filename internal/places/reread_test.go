package places

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/location"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
)

// clickHouse holds accounts' newest records, each costing one row to read.
type clickHouse struct {
	accounts []*contentv1.Account
	err      error
	asked    int
}

func account(id string, version int64, partial bool, name, bio string) *contentv1.Account {
	return &contentv1.Account{Envelope: &contentv1.Envelope{Id: id, Platform: id[:2], Version: version, Partial: partial},
		DisplayName: name, Bio: &contentv1.Text{Text: bio}}
}

func (c *clickHouse) Accounts(_ context.Context, platform, after string, n int, rows uint64, read *atomic.Uint64, each func(*contentv1.Account) error) (archive.AccountPage, error) {
	c.asked++
	var p archive.AccountPage
	if c.err != nil {
		return p, c.err
	}
	last := ""
	for _, a := range c.accounts {
		if id := a.GetEnvelope().GetId(); id[:2] != platform || id <= after {
			continue
		}
		if read.Add(1) > rows {
			return p, fmt.Errorf("%w: accounts", archive.ErrTooManyRows)
		}
		p.Accounts, last = p.Accounts+1, a.GetEnvelope().GetId()
		if a.GetHandle() == "unreadable" {
			p.Unreadable++
		} else if err := each(a); err != nil {
			return p, err
		}
		if p.Accounts == n {
			p.Last = last
			break
		}
	}
	return p, nil
}

func newJob(t *testing.T, ch *clickHouse) (*Reread, func(q string) string) {
	t.Helper()
	db := testenv.Postgres(t)
	ctx := context.Background()
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	lists, err := location.Default()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2027, 1, 1, 7, 0, 0, 0, time.UTC)
	j := &Reread{Store: store.New(db, time.UTC), Lists: lists, Run: 1, Rows: 1000, Now: func() time.Time { return now },
		Open: func(context.Context) (Archive, error) { return ch, nil }}
	return j, func(q string) string {
		t.Helper()
		rows, err := db.Query(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		got, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(got, "\n")
	}
}

const (
	inputs = `SELECT concat_ws(' ', account_id, 'v' || record_version, record->0->>'s', record->0->>'c', CASE WHEN decide_after IS NULL THEN 'settled' END)
		FROM analysis.location_inputs ORDER BY 1`
	progress = `SELECT concat_ws('/', run, platform, after_id, accounts, stated, stored, unreadable, (done_at IS NOT NULL)::text) FROM analysis.location_rereads ORDER BY run`
)

// TestReread: every account's record is read once, page by page over the
// platforms; what a newer record said stays; a partial record only fills.
func TestReread(t *testing.T) {
	defer func(n int) { pageAccounts = n }(pageAccounts)
	pageAccounts = 2
	ch := &clickHouse{accounts: []*contentv1.Account{
		account("fb:account:1", 3, false, "متجر", "بغداد الكرادة"),
		account("fb:account:2", 3, false, "متجر", "من البصرة"),       // known here by a newer record
		account("fb:account:3", 3, false, "متجر", "اهلا"),            // states nothing any more
		account("ig:account:1", 3, true, "علي", ""),                  // a commenter of whom nothing is known
		account("ig:account:2", 3, true, "اخبار الموصل", ""),         // a partial record that fills
		account("ig:account:3", 3, true, "اخبار الموصل", "من اربيل"), // and one that doesn't
		account("yt:account:1", 3, false, "قناة", "من اربيل"),
		{Envelope: &contentv1.Envelope{Id: "yt:account:2"}, Handle: "unreadable"},
	}}
	j, get := newJob(t, ch)
	ctx := context.Background()
	basra := j.Lists.Stated(location.Profile{Location: location.Place{City: "Basra"}})
	if _, err := j.Store.UpsertLocationRecords(ctx, []core.LocationRecord{
		{AccountID: "fb:account:2", Version: 9, Observations: basra[:0]}, {AccountID: "fb:account:3", Version: 3, Observations: basra},
		{AccountID: "ig:account:3", Version: 1, Observations: basra}}); err != nil {
		t.Fatal(err)
	}
	if err := j.Do(ctx); err != nil {
		t.Fatal(err)
	}
	if got, want := get(inputs), strings.Join([]string{
		"fb:account:1 v3 IQ-BG IQ", "fb:account:2 v9 settled", "fb:account:3 v3", "ig:account:2 v3 IQ-NI IQ", "ig:account:3 v1 IQ-BA IQ", "yt:account:1 v3 IQ-AR IQ",
	}, "\n"); got != want {
		t.Errorf("stored:\n%s\nwant:\n%s", got, want)
	}
	if got := get(progress); got != "1/yt//8/5/4/1/true" {
		t.Errorf("progress %s", got)
	}
	// Done once; another number reads all again.
	asked := ch.asked
	if err := j.Do(ctx); err != nil || ch.asked != asked {
		t.Errorf("read again: %v", err)
	}
	j.Run = 2
	if err := j.Do(ctx); err != nil {
		t.Fatal(err)
	}
	if got := strings.Split(get(progress), "\n"); len(got) != 2 || !strings.HasPrefix(got[1], "2/yt//8/5/") {
		t.Errorf("progress %q", got)
	}
}

// TestRereadGoesOn: a run ends where the hour's rows do, and the next hour goes
// on with the same page.
func TestRereadGoesOn(t *testing.T) {
	defer func(n int) { pageAccounts = n }(pageAccounts)
	pageAccounts = 2
	ch := &clickHouse{}
	for i := range 7 {
		ch.accounts = append(ch.accounts, account(fmt.Sprintf("tt:account:%d", i), 1, false, "", "من البصرة"))
	}
	j, get := newJob(t, ch)
	now := j.Now()
	j.Now = func() time.Time { return now }
	j.Rows = 3
	var steps []string
	for range 4 {
		if err := j.Do(context.Background()); err != nil {
			t.Fatal(err)
		}
		steps = append(steps, get(progress))
		now = now.Add(time.Hour)
	}
	if want := []string{"1/tt/tt:account:1/2/2/2/0/false", "1/tt/tt:account:3/4/4/4/0/false", "1/yt//7/7/7/0/false", "1/yt//7/7/7/0/true"}; !slices.Equal(steps, want) {
		t.Errorf("steps:\n%s", strings.Join(steps, "\n"))
	}
}

// TestRereadWithoutTheRight: it isn't an error, and it asks once an hour.
func TestRereadWithoutTheRight(t *testing.T) {
	ch := &clickHouse{err: fmt.Errorf("%w: accounts", archive.ErrNoRight)}
	j, get := newJob(t, ch)
	now := j.Now()
	j.Now = func() time.Time { return now }
	ctx := context.Background()
	for range 3 {
		if err := j.Do(ctx); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Minute)
	}
	if ch.asked != 1 {
		t.Errorf("asked %d times in three minutes", ch.asked)
	}
	// The login comes later: first there is none, then it may read.
	j.Open = func(context.Context) (Archive, error) { return nil, archive.ErrNoLogin }
	j.db = nil
	now = now.Add(time.Hour)
	if err := j.Do(ctx); err != nil {
		t.Fatal(err)
	}
	j.Open = func(context.Context) (Archive, error) { return ch, nil }
	ch.err = nil
	now = now.Add(time.Hour)
	if err := j.Do(ctx); err != nil || get(progress) != "1/yt//0/0/0/0/true" {
		t.Errorf("%v, %s", err, get(progress))
	}
	// Another error is one.
	ch.err = errors.New("gone")
	j.Run = 2
	if err := j.Do(ctx); err == nil {
		t.Error("an error passed over")
	}
}
