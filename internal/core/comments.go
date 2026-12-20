package core

import "time"

// Why an item is read (owner D-093, item 6). A post is always read; a
// comment is read when it names a tracked brand, when its post's account
// is in the hot tier, when it is among its post's top comments by likes
// plus replies, or when it falls in the fixed sample. Any other comment is
// held, unread.
const (
	ReadPost   = "post"
	ReadBrand  = "brand"
	ReadHot    = "hot"
	ReadTop    = "top"
	ReadSample = "sample"
)

// CommentCounts is one observation of a comment's counts, from its own
// record or from content.metrics.v1: Score is its likes (else the
// reactions' total) plus its replies.
type CommentCounts struct {
	ContentID  string
	PostID     string
	Platform   string
	Score      int64
	ObservedAt time.Time
}
