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

// Why a personal-data erasure is refused (contracts v1.15.0,
// ErasureRefusal): it can't be applied and isn't tried again. Somebody has to
// look, and the record has to be sent again.
const (
	// ErasureInvalid: the record fails the contract's checks.
	ErasureInvalid = "invalid"
	// ErasureReplacementTaken: its replacement ID already stands for another
	// subject.
	ErasureReplacementTaken = "replacement_taken"
)

// NamesSubject reports whether an erasure's request ID holds a subject's ID.
// Such a request can't be answered or logged without naming the subject.
func NamesSubject(requestID string) bool {
	return strings.Contains(requestID, ":account:") || strings.Contains(requestID, "person:")
}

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

	// On Facebook an account's ID can be a code that is another one a day
	// later (contracts v1.18.0). SubjectHandleHash is the hash of the
	// person's handle (contracts.FacebookHandleSHA256); SubjectAliases are
	// their other IDs. Each is erased like SubjectID, under the same
	// replacement.
	SubjectHandleHash string
	SubjectAliases    []string
}

// MaxErasureIDs is the most other IDs one request may bring.
const MaxErasureIDs = 5000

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

// ReplaceAuthor puts rep in place of the item's author, whoever this reading
// says it is, with what the reading says about them. The item's source stays
// as it is.
func (it *Item) ReplaceAuthor(rep string) {
	old := it.AuthorID
	it.AuthorID, it.AuthorKey, it.AuthorIsSource = rep, []byte(rep), rep == it.SourceID
	it.AuthorNameRead, it.AuthorLocation = false, nil
	if old != it.SourceID {
		it.Accounts = slices.DeleteFunc(it.Accounts, func(a Account) bool { return a.ID == old })
	}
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

// Describes reports whether a media file describes the account id itself,
// rather than being content: the account's own profile picture or banner, or
// the cover of a sound it made, which is often its profile picture (contracts
// v1.15.0; a sound's account is the one that made it).
func (m *MediaJob) Describes(id string) bool {
	if id == "" {
		return false
	}
	return (m.Role == "profile_picture" || m.Role == "banner") && m.OwnerContentID == id || m.SourceID == id && m.SoundCover()
}

// SoundCover reports whether the file is a picture that belongs to a sound
// ("tt:audio:<id>").
func (m *MediaJob) SoundCover() bool {
	_, rest, _ := strings.Cut(m.OwnerContentID, ":")
	return m.Kind == "image" && strings.HasPrefix(rest, "audio:")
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

// Until 22 December 2026 fbs filed some Facebook posts under their own
// account's number: "fb:post:<n>" for the account "fb:account:<n>". A number
// is never both an account's and a post's, so such an ID is no post's: it
// names the account.
const (
	fbAccountPrefix = "fb:account:"
	fbPostPrefix    = "fb:post:"
)

// fbPagePrefix is how fbs's own topics (fb.*) name an account.
const fbPagePrefix = "fb:page:"

// AccountForms are the IDs an account is filed under here: a Facebook
// account's in the contract ("fb:account:<n>") and in fbs's own topics
// ("fb:page:<n>"), the contract's first; any other ID as it is.
func AccountForms(id string) []string {
	if n, ok := strings.CutPrefix(id, fbPagePrefix); ok {
		return []string{fbAccountPrefix + n, id}
	}
	if n, ok := strings.CutPrefix(id, fbAccountPrefix); ok && !IsReplacementID(id) {
		return []string{id, fbPagePrefix + n}
	}
	return []string{id}
}

// AccountPost is the ID a post filed under the account's own number has;
// "" for an account of another platform, or an erased one.
func AccountPost(account string) string { return swapPrefix(account, fbAccountPrefix, fbPostPrefix) }

// PostAccount is the account a post's ID would name, were it filed under
// that account's number; "" for another platform's post.
func PostAccount(post string) string { return swapPrefix(post, fbPostPrefix, fbAccountPrefix) }

func swapPrefix(id, old, prefix string) string {
	n, ok := strings.CutPrefix(id, old)
	if !ok || n == "" || strings.Trim(n, "0123456789") != "" {
		return ""
	}
	return prefix + n
}

// ErasedPost is the ID that takes the place of a post filed under an erased
// account's number, for the comments on it and its files:
// "fb:post:erased:<random>", from the account's replacement
// "fb:account:erased:<random>". It is no post's. fbs sends the comments
// again under the same one.
func ErasedPost(rep string) string { return fbPostPrefix + strings.TrimPrefix(rep, fbAccountPrefix) }

// Misfiled reports whether the item is a post filed under its account's own
// number, or a comment on one.
func (it *Item) Misfiled() bool {
	post := AccountPost(it.SourceID)
	return post != "" && (it.ContentID == post || it.ThreadID == post)
}

// MovedPost reports whether the comment, stored under the post old, now
// names another: a Facebook comment changes post only when fbs reads a post
// filed under its page's number again, and files it under its real ID. A
// record from before that never moves it back.
func (it *Item) MovedPost(old string) bool {
	return it.Kind != KindPost && old != "" && it.ThreadID != old && strings.HasPrefix(old, fbPostPrefix) &&
		strings.HasPrefix(it.ThreadID, fbPostPrefix) && !it.Misfiled()
}

// ReplacePost puts rep in place of the post old as the item's thread and
// parent, and reports whether anything changed.
func (it *Item) ReplacePost(old, rep string) bool {
	changed := false
	if old != "" && it.ThreadID == old {
		it.ThreadID, changed = rep, true
	}
	if old != "" && it.ParentID == old {
		it.ParentID, changed = rep, true
	}
	return changed
}
