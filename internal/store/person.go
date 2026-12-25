package store

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// On Facebook the ID of most commenters is a code ("pfbid...") that is
// another one a day later, so counted by their IDs one person is many. A
// person is therefore counted by the number, else by the handle; a writer
// with only a code counts as a comment, not as a person (the master,
// 25 Dec 2026).

// codePrefix starts a Facebook account ID that is a code.
const codePrefix = "fb:account:pfbid"

// handlePrefix starts the ID of a Facebook person counted by their handle.
// It is ours alone: it names no account, and no record carries it.
const handlePrefix = "fb:handle:"

// isCode reports whether an account ID is a Facebook code.
func isCode(id string) bool { return strings.HasPrefix(id, codePrefix) }

// personOf is the ID an item's writer is counted by: the account ID, for a
// code the handle's; "" for a code without a handle.
func personOf(it *core.Item) string {
	if !isCode(it.AuthorID) {
		return it.AuthorID
	}
	for _, a := range it.Accounts {
		if a.ID == it.AuthorID && a.Handle != "" {
			return handlePrefix + strings.ToLower(a.Handle)
		}
	}
	return ""
}

// storedPerson is personOf for a stored account.
func storedPerson(ctx context.Context, tx pgx.Tx, id string) (string, error) {
	if !isCode(id) {
		return id, nil
	}
	var handle string
	err := tx.QueryRow(ctx, `SELECT lower(handle) FROM analysis.accounts WHERE account_id = $1 AND handle <> ''`, id).Scan(&handle)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return handlePrefix + handle, err
}

// personJoin joins the handles of the writers with a code to
// analysis.content_items c, for personKey.
const personJoin = `LEFT JOIN analysis.accounts p ON p.account_id = c.author_id AND p.account_id LIKE '` + codePrefix + `%' AND p.handle <> ''`

// personKey is the key an item's writer is counted by: author_key, for a
// code "fb:handle:<handle>", and NULL for a code without a handle.
const personKey = `CASE WHEN c.author_id LIKE '` + codePrefix + `%' THEN convert_to('` + handlePrefix + `' || lower(p.handle), 'UTF8') ELSE c.author_key END`

// personID is personKey as an ID, from author_id.
const personID = `CASE WHEN c.author_id LIKE '` + codePrefix + `%' THEN '` + handlePrefix + `' || lower(p.handle) ELSE c.author_id END`

// heldPersonKey is personKey for a held comment (analysis.comment_holds h),
// whose accounts are kept in the comment only.
const heldPersonKey = `CASE WHEN h.item->>'AuthorID' LIKE '` + codePrefix + `%' THEN (
				SELECT convert_to('` + handlePrefix + `' || lower(x->>'Handle'), 'UTF8')
				FROM jsonb_array_elements(CASE WHEN jsonb_typeof(h.item->'Accounts') = 'array' THEN h.item->'Accounts' ELSE '[]' END) x
				WHERE x->>'ID' = h.item->>'AuthorID' AND x->>'Handle' <> '' LIMIT 1) ELSE h.author_key END`
