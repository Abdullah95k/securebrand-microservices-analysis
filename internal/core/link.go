package core

import (
	"regexp"
	"strconv"
	"strings"
)

var (
	digits    = regexp.MustCompile(`^[0-9]{1,19}$`)
	youtubeID = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)
)

// PostLink is a post's public address, made from its ID: the address its
// collector sends holds the account's handle on some platforms, so it isn't
// kept. "" when contentID isn't a post's, or its form isn't known.
func PostLink(contentID string) string {
	platform, id, ok := strings.Cut(contentID, ":post:")
	switch {
	case !ok:
	case platform == "fb" && digits.MatchString(id):
		return "https://www.facebook.com/" + id
	case platform == "tt" && digits.MatchString(id):
		// The number decides; TikTok puts the right handle in itself.
		return "https://www.tiktok.com/@_/video/" + id
	case platform == "yt" && youtubeID.MatchString(id):
		return "https://www.youtube.com/watch?v=" + id
	case platform == "ig" && digits.MatchString(id):
		if n, err := strconv.ParseUint(id, 10, 64); err == nil && n > 0 {
			return "https://www.instagram.com/p/" + shortcode(n) + "/"
		}
	}
	return ""
}

// shortcode writes a post's number as Instagram does in its addresses: in
// base 64, the highest digit first.
func shortcode(n uint64) string {
	const letters = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	var b [11]byte
	i := len(b)
	for ; n > 0; n /= 64 {
		i--
		b[i] = letters[n%64]
	}
	return string(b[i:])
}
