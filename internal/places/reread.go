// Package places reads the accounts' newest records from the platform's
// ClickHouse for what they state about where they are (owner D-101, D-201,
// docs/master/location-plan.md): all of them once more, for accounts whose
// records left Kafka before the rules knew their signs, and a sample for a
// person's check of the rules.
package places

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/adapter"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/location"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// platforms are the codes in the accounts' IDs, in the order of the reading.
var platforms = []string{"fb", "ig", "tt", "yt"}

// pageAccounts is how many accounts one question asks for (a test lowers it).
// Each part of the table gives at least 8,192 rows to a question, so small
// pages would read the same rows many times.
var pageAccounts = 20_000

const (
	// stint is how long one run goes on; the next goes on from there.
	stint = time.Minute
	// storeAccounts is how many are written in one transaction.
	storeAccounts = 500
	// againAfter is how long it waits when it can't read at all.
	againAfter = time.Hour
	// RowsPerHour is the most rows read in an hour. The login's own limit is
	// 1 billion, of which the comments' check takes up to 600 million.
	RowsPerHour = 200_000_000
)

// Archive is the platform's ClickHouse (*archive.DB).
type Archive interface {
	Accounts(ctx context.Context, platform, after string, n int, rows uint64, read *atomic.Uint64, each func(*contentv1.Account) error) (archive.AccountPage, error)
}

// Reread reads every account's newest record once for each run.
type Reread struct {
	Store *store.Store
	Lists *location.Lists
	// Open connects to ClickHouse, at the first need of it.
	Open func(context.Context) (Archive, error)
	// Run is the reading's number: the same one goes on where it stopped and
	// is done once, another reads all again.
	Run  int
	Rows uint64 // an hour
	Now  func() time.Time

	db   Archive
	hour archive.Hour
	wait time.Time // no login, or no right: not before then
}

// Do goes on with the reading for a stint. Without a login or the right to read
// the accounts it says so and tries again an hour later.
func (j *Reread) Do(ctx context.Context) error {
	if j.Now().Before(j.wait) {
		return nil
	}
	_, err := j.Store.AloneOnLocationReread(ctx, func() error { return j.do(ctx) })
	if errors.Is(err, archive.ErrNoRight) || errors.Is(err, archive.ErrNoLogin) {
		j.wait = j.Now().Add(againAfter)
		slog.Warn("analysis: the accounts' records aren't read from ClickHouse", "run", j.Run, "why", err)
		return nil
	}
	return err
}

func (j *Reread) do(ctx context.Context) error {
	r, err := j.Store.OpenLocationReread(ctx, j.Run)
	if err != nil || r.Done {
		return err
	}
	before := r.Accounts
	for began := time.Now(); time.Since(began) < stint && !r.Done; {
		ok, err := j.page(ctx, &r)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		if err := j.Store.SaveLocationReread(ctx, r); err != nil {
			return err
		}
	}
	if r.Done || r.Accounts > before {
		slog.Info("analysis: accounts' records read from ClickHouse", "run", r.Run, "platform", r.Platform, "accounts", r.Accounts,
			"stated", r.Stated, "stored", r.Stored, "unreadable", r.Unreadable, "done", r.Done)
	}
	return nil
}

// page reads the next accounts. ok is false when the hour's rows don't suffice;
// the next run then begins with the same ones.
func (j *Reread) page(ctx context.Context, r *store.LocationReread) (ok bool, err error) {
	if j.db == nil {
		db, err := j.Open(ctx)
		if err != nil {
			return false, err
		}
		j.db = db
	}
	if r.Platform == "" {
		r.Platform = platforms[0]
	}
	var p archive.AccountPage
	var stated, stored int64
	ok, err = j.hour.Ask(j.Now(), j.Rows, func(rows uint64, read *atomic.Uint64) (err error) {
		stated, stored = 0, 0
		var recs []core.LocationRecord
		flush := func() error {
			n, err := j.Store.UpsertLocationRecords(ctx, recs)
			stored, recs = stored+int64(n), recs[:0]
			return err
		}
		p, err = j.db.Accounts(ctx, r.Platform, r.After, pageAccounts, rows, read, func(m *contentv1.Account) error {
			rec := adapter.LocationRecord(m, j.Lists)
			if len(rec.Observations) > 0 {
				stated++
			} else if rec.Partial {
				return nil // a commenter's handle and name that say nothing: no row for it
			}
			if recs = append(recs, *rec); len(recs) < storeAccounts {
				return nil
			}
			return flush()
		})
		if err == nil && len(recs) > 0 {
			err = flush()
		}
		return err
	})
	if err != nil || !ok {
		return false, err
	}
	for outcome, n := range map[string]int64{"read": int64(p.Accounts - p.Unreadable), "stored": stored, "undecodable": int64(p.Unreadable)} {
		ametrics.LocationRecords.WithLabelValues(outcome).Add(float64(n))
	}
	r.Accounts, r.Unreadable = r.Accounts+int64(p.Accounts), r.Unreadable+int64(p.Unreadable)
	r.Stated, r.Stored = r.Stated+stated, r.Stored+stored
	if r.After = p.Last; r.After != "" {
		return true, nil
	}
	if i := slices.Index(platforms, r.Platform) + 1; i == 0 {
		return false, fmt.Errorf("accounts' records: %q isn't a platform", r.Platform)
	} else if i < len(platforms) {
		r.Platform = platforms[i]
	} else {
		r.Done = true
	}
	return true, nil
}
