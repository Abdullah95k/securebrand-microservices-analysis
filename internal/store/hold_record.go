package store

import (
	"encoding/json"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// A held comment's record (analysis.comment_holds.item) is its core.Item as
// JSON: whole, or short (analysis.comments.short_holds). The short one leaves
// out what is empty and what its row has as a column. heldItem and readHold
// read both.

// heldColumns are the fields a short record leaves out because they are
// columns of its row. AuthorID isn't one: SQL looks for it in the record
// (heldPersonKey), as for the accounts' IDs (heldAccounts).
var heldColumns = []string{"ContentID", "Platform", "SourceID", "ThreadID", "AuthorKey", "CreatedAt", "ObservedAt", "Version", "Status"}

// heldItem is the record of a held comment (analysis.comment_holds h) with
// its columns filled in, for readHold; what the record itself says wins. A
// comment is held visible; h.status is what became of it since.
const heldItem = `jsonb_build_object('ContentID', h.content_id, 'Platform', h.platform, 'SourceID', h.source_id, 'ThreadID', h.post_id,
	'ParentID', h.post_id, 'AuthorKey', encode(h.author_key, 'base64'), 'CreatedAt', h.created_at, 'ObservedAt', h.observed_at,
	'Version', h.version, 'Status', 'visible') || h.item`

// heldRecord is a held comment's record as it is kept.
type heldRecord struct {
	core.Item
	Accounts []heldAccount
}

// heldAccount is an account of it. Without a Platform it is on the comment's
// own; without a URL on TikTok, its URL is made of its handle.
type heldAccount struct {
	ID          string
	Platform    *string `json:",omitempty"`
	Handle      string  `json:",omitempty"`
	DisplayName string  `json:",omitempty"`
	URL         *string `json:",omitempty"`
}

// heldURL is the URL that goes without saying for an account.
func heldURL(platform, handle string) string {
	if platform != "tiktok" || handle == "" {
		return ""
	}
	return "https://www.tiktok.com/@" + handle
}

// shortHold is a comment's record without what is empty or a column.
func shortHold(it *core.Item) ([]byte, error) {
	r := heldRecord{Item: *it}
	for _, a := range it.Accounts {
		h := heldAccount{ID: a.ID, Handle: a.Handle, DisplayName: a.DisplayName}
		if a.Platform != it.Platform {
			h.Platform = &a.Platform
		}
		if a.URL != heldURL(a.Platform, a.Handle) {
			h.URL = &a.URL
		}
		r.Accounts = append(r.Accounts, h)
	}
	rec, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(rec, &fields); err != nil {
		return nil, err
	}
	for _, c := range heldColumns {
		delete(fields, c)
	}
	for name, v := range fields {
		switch string(v) {
		case `null`, `""`, `false`, `0`:
			if name != "ParentID" { // none at all: heldItem would give its post
				delete(fields, name)
			}
		}
	}
	if it.ParentID == it.ThreadID {
		delete(fields, "ParentID")
	}
	return json.Marshal(fields)
}

// readHold reads a held comment's record, whole or short, as heldItem gives
// it.
func readHold(rec []byte) (*core.Item, error) {
	var r heldRecord
	if err := json.Unmarshal(rec, &r); err != nil {
		return nil, err
	}
	it := r.Item
	for _, h := range r.Accounts {
		a := core.Account{ID: h.ID, Platform: it.Platform, Handle: h.Handle, DisplayName: h.DisplayName}
		if h.Platform != nil {
			a.Platform = *h.Platform
		}
		if a.URL = heldURL(a.Platform, a.Handle); h.URL != nil {
			a.URL = *h.URL
		}
		it.Accounts = append(it.Accounts, a)
	}
	return &it, nil
}
