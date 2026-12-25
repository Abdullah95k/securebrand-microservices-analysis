package store

// On Facebook the ID of most commenters is a code ("pfbid...") that is
// another one a day later, so counted by their IDs one person is many. A
// person is therefore counted by the number, else by the handle; a writer
// with only a code counts as a comment, not as a person (the master,
// 25 Dec 2026).

// codePrefix starts a Facebook account ID that is a code.
const codePrefix = "fb:account:pfbid"

// personJoin joins the handles of the writers with a code to
// analysis.content_items c, for personKey.
const personJoin = `LEFT JOIN analysis.accounts p ON p.account_id = c.author_id AND p.account_id LIKE '` + codePrefix + `%' AND p.handle <> ''`

// personKey is the key an item's writer is counted by: author_key, for a
// code "fb:handle:<handle>", and NULL for a code without a handle.
const personKey = `CASE WHEN c.author_id LIKE '` + codePrefix + `%' THEN convert_to('fb:handle:' || lower(p.handle), 'UTF8') ELSE c.author_key END`

// heldPersonKey is personKey for a held comment (analysis.comment_holds h),
// whose accounts are kept in the comment only.
const heldPersonKey = `CASE WHEN h.item->>'AuthorID' LIKE '` + codePrefix + `%' THEN (
				SELECT convert_to('fb:handle:' || lower(x->>'Handle'), 'UTF8')
				FROM jsonb_array_elements(CASE WHEN jsonb_typeof(h.item->'Accounts') = 'array' THEN h.item->'Accounts' ELSE '[]' END) x
				WHERE x->>'ID' = h.item->>'AuthorID' AND x->>'Handle' <> '' LIMIT 1) ELSE h.author_key END`
