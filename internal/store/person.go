package store

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"

	contracts "github.com/abdullah95k/securebrand-contracts"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// On Facebook the ID of most commenters is a code ("pfbid...") that is
// another one a day later, so counted by their IDs one person is many. A
// person is therefore counted by the number, else by the handle; a writer
// with only a code counts as a comment, not as a person (the master,
// 25 Dec 2026).

// codePrefix starts a Facebook account ID that is a code.
const codePrefix = "fb:account:pfbid"

// handlePrefix starts the ID of a Facebook person counted by their handle;
// the handle's hash follows (contracts.FacebookHandleSHA256), so the name
// itself, often the real one, isn't kept a second time, and an erasure finds
// the person by the hash it brings. It is ours alone: it names no account,
// and no record carries it.
const handlePrefix = "fb:handle:"

// handleID is the ID of the person whose handle has the hash; "" for none.
func handleID(hash string) string {
	if hash == "" {
		return ""
	}
	return handlePrefix + hash
}

// handleHash is contracts.FacebookHandleSHA256 in SQL, of the expression
// handle; NULL without one.
func handleHash(handle string) string {
	name := `replace(lower(` + handle + `), '.', '')`
	return `CASE WHEN ` + name + ` <> '' THEN encode(sha256(convert_to('fb|handle|' || ` + name + `, 'UTF8')), 'hex') END`
}

// isCode reports whether an account ID is a Facebook code.
func isCode(id string) bool { return strings.HasPrefix(id, codePrefix) }

// handleKey is the ID a Facebook account's person is counted by when the
// account is a code, from the handle; "" for an account of another platform,
// or one without a handle. An erasure keeps its keyed hash.
func handleKey(a core.Account) string {
	if !strings.HasPrefix(a.ID, "fb:account:") || core.IsReplacementID(a.ID) {
		return ""
	}
	return handleID(contracts.FacebookHandleSHA256(a.Handle))
}

// personOf is the ID an item's writer is counted by: the account ID, for a
// code the handle's; "" for a code without a handle.
func personOf(it *core.Item) string {
	if !isCode(it.AuthorID) {
		return it.AuthorID
	}
	for _, a := range it.Accounts {
		if a.ID == it.AuthorID && a.Handle != "" {
			return handleKey(a)
		}
	}
	return ""
}

// storedPerson is personOf for a stored account.
func storedPerson(ctx context.Context, tx pgx.Tx, id string) (string, error) {
	if !isCode(id) {
		return id, nil
	}
	a := core.Account{ID: id}
	err := tx.QueryRow(ctx, `SELECT coalesce(handle, '') FROM analysis.accounts WHERE account_id = $1`, id).Scan(&a.Handle)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return handleKey(a), err
}

// personJoin joins the handles of the writers with a code to
// analysis.content_items c, for personKey.
const personJoin = `LEFT JOIN analysis.accounts p ON p.account_id = c.author_id AND p.account_id LIKE '` + codePrefix + `%' AND p.handle <> ''`

// personKey is the key an item's writer is counted by: author_key, for a
// code that of its handle (handleID), and NULL for a code without a handle.
var personKey = `CASE WHEN c.author_id LIKE '` + codePrefix + `%' THEN convert_to('` + handlePrefix + `' || ` + handleHash("p.handle") + `, 'UTF8') ELSE c.author_key END`

// personID is personKey as an ID, from author_id.
var personID = `CASE WHEN c.author_id LIKE '` + codePrefix + `%' THEN '` + handlePrefix + `' || ` + handleHash("p.handle") + ` ELSE c.author_id END`

// heldPersonKey is personKey for a held comment (analysis.comment_holds h),
// whose accounts are kept in the comment only.
var heldPersonKey = `CASE WHEN h.item->>'AuthorID' LIKE '` + codePrefix + `%' THEN (
				SELECT convert_to('` + handlePrefix + `' || ` + handleHash("x->>'Handle'") + `, 'UTF8')
				FROM ` + heldAccounts + ` x
				WHERE x->>'ID' = h.item->>'AuthorID' AND x->>'Handle' <> '' LIMIT 1) ELSE h.author_key END`
