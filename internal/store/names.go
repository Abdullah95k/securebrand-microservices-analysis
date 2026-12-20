package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// accountName is an account's handle and display name. The published
// records carry them next to the account IDs (contracts v1.3.0/v1.4.0;
// the owner, 20 Dec 2026: names, not only IDs).
type accountName struct{ handle, name string }

// accountNames returns the latest handles and names of accounts, as the
// records naming them carried them (analysis.accounts). Empty IDs are
// ignored; an account not known yet is absent.
func accountNames(ctx context.Context, tx pgx.Tx, ids ...string) (map[string]accountName, error) {
	want := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id != "" && !seen[id] {
			seen[id] = true
			want = append(want, id)
		}
	}
	out := make(map[string]accountName, len(want))
	if len(want) == 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx, `SELECT account_id, coalesce(handle, ''), coalesce(display_name, '')
		FROM analysis.accounts WHERE account_id = ANY($1)`, want)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var a accountName
		if err := rows.Scan(&id, &a.handle, &a.name); err != nil {
			return nil, err
		}
		out[id] = a
	}
	return out, rows.Err()
}

// nameOf is an account's handle and name: as the item's own record
// carried them when the item came with them (it.Accounts), else the
// latest known.
func nameOf(it *core.Item, names map[string]accountName, id string) accountName {
	a := names[id]
	if it == nil {
		return a
	}
	for _, x := range it.Accounts {
		if x.ID != id {
			continue
		}
		if x.Handle != "" {
			a.handle = x.Handle
		}
		if x.DisplayName != "" {
			a.name = x.DisplayName
		}
	}
	return a
}

// itemNames sets an analysis.result.v1 record's account and author
// handles and names. The account's name falls back to the item's source
// name. An author the platform hid (no author ID) gets none.
func itemNames(ev *analysisv1.ItemAnalysis, it *core.Item, names map[string]accountName) {
	acc := nameOf(it, names, ev.GetAccountId())
	ev.AccountHandle, ev.AccountName = acc.handle, acc.name
	if ev.AccountName == "" {
		ev.AccountName = it.SourceName
	}
	if id := ev.GetAuthorId(); id != "" {
		au := nameOf(it, names, id)
		ev.AuthorHandle, ev.AuthorName = au.handle, au.name
	}
}

// mediaNames sets an analysis.media.v1 record's account handle and name
// and, when the item holding the file has an author other than the
// account (a comment's photo), that author's ID, handle and name
// (contracts v1.4.0). The owner item is looked up at ownerTime, its
// creation time; an owner not stored gives no author, and its source name
// is the account's name when the account has none.
func mediaNames(ctx context.Context, tx pgx.Tx, ev *analysisv1.MediaAnalysis, ownerTime time.Time) error {
	var author, sourceName *string
	err := tx.QueryRow(ctx, `SELECT author_id, source_name FROM analysis.content_items WHERE created_at = $1 AND content_id = $2`,
		ownerTime, ev.GetOwnerId()).Scan(&author, &sourceName)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if a := deref(author); a != "" && a != ev.GetAccountId() && ownerKind(a) == "account" {
		ev.AuthorId = a
	}
	names, err := accountNames(ctx, tx, ev.GetAccountId(), ev.GetAuthorId())
	if err != nil {
		return err
	}
	acc := names[ev.GetAccountId()]
	ev.AccountHandle, ev.AccountName = acc.handle, acc.name
	if ev.AccountName == "" {
		ev.AccountName = deref(sourceName)
	}
	if ev.AuthorId != "" {
		au := names[ev.AuthorId]
		ev.AuthorHandle, ev.AuthorName = au.handle, au.name
	}
	return nil
}
