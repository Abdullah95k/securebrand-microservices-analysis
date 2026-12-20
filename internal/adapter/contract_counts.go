package adapter

import (
	"fmt"

	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"
	"google.golang.org/protobuf/proto"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// A comment's counts rank it among its post's comments (owner D-093: the
// top comments by likes plus replies are always read). They come with the
// comment's own record, with a partial record carrying only them, and on
// content.metrics.v1 (Decoder.CommentMetrics).

// commentScore is a comment's likes (else the total of its reactions by
// type) plus its replies; ok is false when the record carried none of
// them. A hidden or unset count adds nothing.
func commentScore(e *contentv1.Engagement) (score int64, ok bool) {
	if e == nil {
		return 0, false
	}
	if l := e.GetLikes(); l != nil && l.Value != nil {
		score, ok = max(l.GetValue(), 0), true
	} else {
		for _, r := range e.GetReactions() {
			if r != nil && r.Value != nil {
				score, ok = score+max(r.GetValue(), 0), true
			}
		}
	}
	if r := e.GetReplies(); r != nil && r.Value != nil {
		score, ok = score+max(r.GetValue(), 0), true
	}
	return score, ok
}

// commentCounts is the counts event of a comment record that carries no
// text (a partial record), or nil.
func commentCounts(m *contentv1.Comment) *core.CommentCounts {
	env := m.GetEnvelope()
	score, ok := commentScore(m.GetCounts())
	if !ok || env.GetId() == "" || m.GetPostId() == "" {
		return nil
	}
	return &core.CommentCounts{ContentID: env.GetId(), PostID: m.GetPostId(), Platform: PlatformName(env.GetPlatform()),
		Score: score, ObservedAt: ts(env.GetObservedAt())}
}

// decodeMetrics decodes a content.metrics.v1 record: a comment's counts
// (target_kind comment; parent_id is its post). A post's counts are not
// used.
func decodeMetrics(value []byte) ([]Event, error) {
	var m contentv1.Metrics
	if err := proto.Unmarshal(value, &m); err != nil {
		return nil, err
	}
	env := m.GetEnvelope()
	if env.GetId() == "" {
		return nil, fmt.Errorf("metrics without envelope.id")
	}
	if m.GetTargetKind() != "comment" || m.GetParentId() == "" {
		return nil, nil
	}
	score, ok := commentScore(m.GetCounts())
	if !ok {
		return nil, nil
	}
	return []Event{{Counts: &core.CommentCounts{ContentID: env.GetId(), PostID: m.GetParentId(),
		Platform: PlatformName(env.GetPlatform()), Score: score, ObservedAt: ts(env.GetObservedAt())}}}, nil
}
