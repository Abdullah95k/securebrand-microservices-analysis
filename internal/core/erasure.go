package core

import (
	"slices"
	"strings"
	"time"
)

// Subjects of a personal-data erasure (lifecycle.erasure.v1).
const (
	ErasureAccount = "account" // "<platform>:account:<native id>"
	ErasurePerson  = "person"  // "person:<n>", a person known by their face (REQ-028)
)

// PersonalErasure is a person's request to have their personal data
// deleted (lifecycle.erasure.v1, contracts v1.8.0, the owner's D-098):
// what describes them goes, their posts, comments and media stay, with
// the account's ID replaced by ReplacementID everywhere. A person subject
// has no platform and no replacement.
type PersonalErasure struct {
	EventID, RequestID string
	Subject            string // ErasureAccount or ErasurePerson
	Platform           string
	SubjectID          string
	ReplacementID      string
	OrderRef           string // "D-098/<request reference>"
	RequestedAt        time.Time
}

// IsReplacementID reports whether an account ID is an erased account's
// replacement ("<platform>:account:erased:<random>"): content under it is
// kept, but nothing describing the person behind it is made again (no
// author profile, no account names).
func IsReplacementID(id string) bool { return strings.Contains(id, ":account:erased:") }

// ReplaceAccount puts rep in place of the account old wherever the item
// names it: its source (whose display name goes), its author, and the
// accounts it mentions or tags (whose names go: rep has none). It reports
// whether anything changed.
func (it *Item) ReplaceAccount(old, rep string) bool {
	if old == "" {
		return false
	}
	changed := false
	if it.SourceID == old {
		it.SourceID, it.SourceName, changed = rep, "", true
	}
	if it.AuthorID == old || (len(it.AuthorKey) > 0 && string(it.AuthorKey) == old) {
		it.AuthorID, it.AuthorKey, changed = rep, []byte(rep), true
		// What its name stated about where it is (D-101) goes with it.
		it.AuthorNameRead, it.AuthorLocation = false, nil
	}
	if changed {
		it.AuthorIsSource = it.AuthorID != "" && it.AuthorID == it.SourceID
	}
	n := len(it.Accounts)
	it.Accounts = slices.DeleteFunc(it.Accounts, func(a Account) bool { return a.ID == old })
	return changed || len(it.Accounts) != n
}

// AccountIDs are the account IDs an item names: its source, its author
// and the accounts it mentions.
func (it *Item) AccountIDs() []string {
	ids := make([]string, 0, 2+len(it.Accounts))
	ids = append(ids, it.SourceID, it.AuthorID)
	for _, a := range it.Accounts {
		ids = append(ids, a.ID)
	}
	return ids
}

// Describes reports whether a media file describes the account id itself:
// the account's own profile picture or banner, rather than content.
func (m *MediaJob) Describes(id string) bool {
	return id != "" && (m.Role == "profile_picture" || m.Role == "banner") && m.OwnerContentID == id
}

// ReplaceAccount puts rep in place of the account old as the file's
// account or owner, and reports whether anything changed.
func (m *MediaJob) ReplaceAccount(old, rep string) bool {
	changed := false
	if old != "" && m.SourceID == old {
		m.SourceID, changed = rep, true
	}
	if old != "" && m.OwnerContentID == old {
		m.OwnerContentID, changed = rep, true
	}
	return changed
}
