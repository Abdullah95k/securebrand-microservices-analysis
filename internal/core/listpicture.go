package core

import (
	"strings"

	"github.com/google/uuid"
)

// igFiles is the namespace of igs's media IDs: a file's is the UUIDv5 of
// "<Instagram's number>|<variant>", the same at every read (igs,
// internal/ig/parse/media.go).
var igFiles = uuid.NewSHA1(uuid.NameSpaceURL, []byte("https://securebrand/igs/media"))

// ListPicture is the two media IDs of an Instagram post's picture: of the small
// one that its account's list shows, which comes with the post, and of the
// large one of its page, which comes about a day later. A carousel has both for
// itself, beside its pictures. Empty for anything but an Instagram post. The
// announcements don't say which files are one picture (content.media.v1 does,
// in platform_media_id, and isn't read here), so their IDs are worked out.
func ListPicture(contentID string) (list, page string) {
	pk, ok := strings.CutPrefix(contentID, "ig:post:")
	if !ok || pk == "" {
		return "", ""
	}
	id := func(variant string) string {
		return "ig:media:" + uuid.NewSHA1(igFiles, []byte(pk+"|"+variant)).String()
	}
	return id("list"), id("original")
}
