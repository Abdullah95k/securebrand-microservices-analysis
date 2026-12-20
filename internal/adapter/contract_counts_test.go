package adapter

import (
	"testing"

	"google.golang.org/protobuf/proto"

	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

func count(v int64) *contentv1.Count { return &contentv1.Count{Value: proto.Int64(v)} }

// TestCommentScore (owner D-093): likes plus replies; without likes, the
// reactions' total; a hidden or unset count adds nothing.
func TestCommentScore(t *testing.T) {
	for _, tc := range []struct {
		name  string
		e     *contentv1.Engagement
		score int64
		ok    bool
	}{
		{"none", nil, 0, false},
		{"empty", &contentv1.Engagement{}, 0, false},
		{"likes and replies", &contentv1.Engagement{Likes: count(12), Replies: count(3)}, 15, true},
		{"reactions without likes", &contentv1.Engagement{Reactions: map[string]*contentv1.Count{"like": count(4), "love": count(2)}}, 6, true},
		{"likes over reactions", &contentv1.Engagement{Likes: count(10), Reactions: map[string]*contentv1.Count{"like": count(4)}}, 10, true},
		{"hidden likes", &contentv1.Engagement{Likes: &contentv1.Count{Hidden: true}, Replies: count(2)}, 2, true},
		{"zero is counted", &contentv1.Engagement{Likes: count(0)}, 0, true},
	} {
		if score, ok := commentScore(tc.e); score != tc.score || ok != tc.ok {
			t.Errorf("%s: %d %v, want %d %v", tc.name, score, ok, tc.score, tc.ok)
		}
	}
}

// TestCommentCountsDecoded: a full comment carries its score; a partial
// one with only counts becomes a counts event; content.metrics.v1 gives a
// comment's counts (its parent is the post) and ignores a post's.
func TestCommentCountsDecoded(t *testing.T) {
	var d Decoder
	var c contentv1.Comment
	sample(t, "comment.yt.json", &c)
	b, _ := proto.Marshal(&c)
	evs, err := d.Decode(topics.ContentComment, b)
	if err != nil || len(evs) != 1 || evs[0].Item == nil {
		t.Fatalf("comment: %v %v", evs, err)
	}
	if it := evs[0].Item; !it.Counted || it.Score != 15 || it.ThreadID == "" {
		t.Fatalf("comment counts: counted %v, score %d, post %q", it.Counted, it.Score, it.ThreadID)
	}

	partial := proto.Clone(&c).(*contentv1.Comment)
	partial.Envelope.Partial = true
	partial.Text = nil
	partial.Counts = &contentv1.Engagement{Likes: count(40), Replies: count(2)}
	b, _ = proto.Marshal(partial)
	evs, err = d.Decode(topics.ContentComment, b)
	if err != nil || len(evs) != 1 || evs[0].Counts == nil || evs[0].Item != nil {
		t.Fatalf("partial comment: %v %v", evs, err)
	}
	if cc := evs[0].Counts; cc.Score != 42 || cc.ContentID != c.GetEnvelope().GetId() || cc.PostID != c.GetPostId() || cc.Platform != "youtube" {
		t.Fatalf("partial counts %+v", cc)
	}
	partial.Counts = nil
	b, _ = proto.Marshal(partial)
	if evs, err := d.Decode(topics.ContentComment, b); err != nil || len(evs) != 0 {
		t.Fatalf("partial without counts: %v %v", evs, err)
	}

	var post contentv1.Metrics
	sample(t, "metrics.fb.json", &post)
	b, _ = proto.Marshal(&post)
	if evs, err := d.Decode(topics.ContentMetrics, b); err != nil || len(evs) != 0 {
		t.Fatalf("a post's metrics: %v %v", evs, err)
	}
	m := proto.Clone(&post).(*contentv1.Metrics)
	m.Envelope.Id, m.TargetKind, m.ParentId = "fb:comment:9", "comment", "fb:post:100000000000001"
	m.Counts = &contentv1.Engagement{Likes: count(7), Replies: count(1)}
	b, _ = proto.Marshal(m)
	evs, err = d.Decode(topics.ContentMetrics, b)
	if err != nil || len(evs) != 1 || evs[0].Counts == nil {
		t.Fatalf("a comment's metrics: %v %v", evs, err)
	}
	if cc := evs[0].Counts; cc.ContentID != "fb:comment:9" || cc.PostID != "fb:post:100000000000001" || cc.Score != 8 ||
		cc.Platform != "facebook" || cc.ObservedAt.IsZero() {
		t.Fatalf("metrics counts %+v", cc)
	}
}

// TestMetricsTopics: content.metrics.v1 is read only with the contract's
// input and the comments' metrics on.
func TestMetricsTopics(t *testing.T) {
	if ts := (Decoder{Content: true}).MetricsTopics(); len(ts) != 0 {
		t.Fatalf("off: %v", ts)
	}
	if ts := (Decoder{CommentMetrics: true}).MetricsTopics(); len(ts) != 0 {
		t.Fatalf("no contract input: %v", ts)
	}
	if ts := (Decoder{Content: true, CommentMetrics: true}).MetricsTopics(); len(ts) != 1 || ts[0] != topics.ContentMetrics {
		t.Fatalf("on: %v", ts)
	}
}
