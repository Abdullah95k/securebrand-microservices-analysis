package adapter

import (
	"fmt"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"
	"gopkg.in/yaml.v3"

	contracts "github.com/abdullah95k/securebrand-contracts"
	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// The platform's contract (github.com/abdullah95k/securebrand-contracts):
// content.post.v1 and content.comment.v1 become items.

// decodeContract decodes a contract record. A partial event (only some
// fields set: a deletion, a status change) is never an edit: it yields a
// status change when it says the item is no longer visible, else nothing.
func decodeContract(topic string, value []byte) ([]Event, error) {
	var it *core.Item
	switch topic {
	case topics.ContentPost:
		var m contentv1.Post
		if err := proto.Unmarshal(value, &m); err != nil {
			return nil, err
		}
		if m.GetEnvelope().GetId() == "" {
			return nil, fmt.Errorf("post without envelope.id")
		}
		it = FromContractPost(&m)
	case topics.ContentComment:
		var m contentv1.Comment
		if err := proto.Unmarshal(value, &m); err != nil {
			return nil, err
		}
		if m.GetEnvelope().GetId() == "" {
			return nil, fmt.Errorf("comment without envelope.id")
		}
		it = FromContractComment(&m)
		if it == nil {
			// A partial record with no text: its counts, when it carries
			// them, still rank the comment.
			if c := commentCounts(&m); c != nil {
				return []Event{{Counts: c}}, nil
			}
		}
	}
	if it == nil {
		return nil, nil
	}
	return []Event{{Item: it}}, nil
}

// FromContractPost maps a post: its title, text and description joined in
// that order, the account's name (for per-entity sentiment), and the spans
// of mentioned accounts, which are masked before text leaves.
func FromContractPost(m *contentv1.Post) *core.Item {
	env := m.GetEnvelope()
	it := &core.Item{
		ContentID:  env.GetId(),
		Platform:   PlatformName(env.GetPlatform()),
		Kind:       core.KindPost,
		SourceID:   m.GetAccountId(),
		SourceName: accountName(m.GetAccount()),
		ThreadID:   env.GetId(),
		CreatedAt:  ts(m.GetPublishedAt().GetAt()),
		ObservedAt: ts(env.GetObservedAt()),
		Hashtags:   m.GetHashtags(),
		Version:    env.GetVersion(),
		Status:     status(m.GetStatus()),
		Backfill:   backfill(env),
	}
	if a := m.GetAuthor().GetId(); a != "" {
		it.AuthorID = a
	} else {
		it.AuthorID = m.GetAccountId() // a post is the account's own
	}
	it.AuthorKey = []byte(it.AuthorID)
	it.AuthorIsSource = it.AuthorID == it.SourceID
	addAccount(it, m.GetAccount(), m.GetAccountId())
	addAccount(it, m.GetAuthor(), "")
	for _, refs := range [][]*contentv1.AccountRef{m.GetMentions(), m.GetTagged(), m.GetCoauthors()} {
		for _, r := range refs {
			addAccount(it, r, "")
		}
	}
	if env.GetPartial() {
		return partial(it)
	}
	it.Text, it.RemoveSpans = joinTexts(m.GetTitle(), m.GetText(), m.GetDescription())
	it.TitleOnly = env.GetPlatform() == "yt" && it.Text != "" && m.GetText().GetText() == "" && m.GetDescription().GetText() == ""
	it.LangHint = firstNonEmpty(m.GetText().GetPlatformLanguage(), m.GetTitle().GetPlatformLanguage(), m.GetDescription().GetPlatformLanguage())
	if c := bestCaptions(m.GetCaptions(), it.LangHint); c != nil {
		it.Captions, it.CaptionsLang = strings.TrimSpace(c.GetText()), c.GetLanguage()
		it.CaptionsSource = enumName(c.GetSource().String(), "CAPTION_SOURCE_")
	}
	for _, md := range m.GetMedia() {
		if md.GetMediaId() != "" {
			it.MediaIDs = append(it.MediaIDs, md.GetMediaId())
		}
	}
	for _, md := range m.GetReshare().GetMedia() {
		if md.GetMediaId() != "" {
			it.SharedMediaIDs = append(it.SharedMediaIDs, md.GetMediaId())
		}
	}
	it.More = m.GetCoverage().GetReason() == "list_only" && moreFiles(m)
	return finish(it)
}

// moreFiles reports whether a post from a list has files that the list doesn't
// show: fewer came than it says it has, or it doesn't say.
func moreFiles(m *contentv1.Post) bool {
	n := m.GetExtras().GetFields()[m.GetEnvelope().GetPlatform()+".media_count"].GetNumberValue()
	return n < 1 || float64(len(m.GetMedia())) < n
}

// backfill reports whether the collector sent the record from a backfill
// rather than as live work.
func backfill(env *contentv1.Envelope) bool {
	return env.GetProvenance().GetMode() == contentv1.CrawlMode_CRAWL_MODE_BACKFILL
}

// FromContractComment maps a comment or a reply (depth 1 or more).
func FromContractComment(m *contentv1.Comment) *core.Item {
	env := m.GetEnvelope()
	it := &core.Item{
		ContentID:  env.GetId(),
		Platform:   PlatformName(env.GetPlatform()),
		Kind:       core.KindComment,
		SourceID:   m.GetAccountId(),
		ThreadID:   m.GetPostId(),
		ParentID:   m.GetPostId(),
		CreatedAt:  ts(m.GetPublishedAt().GetAt()),
		ObservedAt: ts(env.GetObservedAt()),
		Version:    env.GetVersion(),
		Depth:      int(m.GetDepth()),
		Status:     status(m.GetStatus()),
		Backfill:   backfill(env),
	}
	if m.GetDepth() > 0 {
		it.Kind = core.KindReply
		if p := m.GetParentCommentId(); p != "" {
			it.ParentID = p
		}
	}
	// A hidden author stays unknown: no ID, no name, and no author for bot
	// scoring.
	if a := m.GetAuthor(); a != nil && !a.GetHidden() {
		it.AuthorID = a.GetAccount().GetId()
		it.AuthorKey = []byte(it.AuthorID)
		it.AuthorIsSource = it.AuthorID != "" && it.AuthorID == it.SourceID
		addAccount(it, a.GetAccount(), "")
	}
	if len(it.AuthorKey) == 0 {
		it.AuthorKey = nil
	}
	if env.GetPartial() {
		return partial(it)
	}
	if s := m.GetSelection(); s != contentv1.CommentSelection_COMMENT_SELECTION_UNSPECIFIED {
		it.Selection = enumName(s.String(), "COMMENT_SELECTION_")
	}
	it.Score, it.Counted = commentScore(m.GetCounts())
	it.Text, it.RemoveSpans = joinTexts(m.GetText())
	it.LangHint = m.GetText().GetPlatformLanguage()
	for _, md := range m.GetAttachments() {
		if md.GetMediaId() != "" {
			it.MediaIDs = append(it.MediaIDs, md.GetMediaId())
		}
	}
	return finish(it)
}

// partial keeps a partial event only when it says the item is gone; any
// other partial event (counts, a field update) never touches the text.
func partial(it *core.Item) *core.Item {
	if it.Status == core.StatusDeleted {
		// No publish time on a partial event; the stored item's own time
		// is used when it is marked.
		return finish(it)
	}
	return nil
}

func finish(it *core.Item) *core.Item {
	if it.CreatedAt.IsZero() {
		it.CreatedAt = it.ObservedAt
	}
	return it
}

// status maps availability: anything but visible counts as gone (the text
// already stored is kept).
func status(s *contentv1.Status) string {
	switch s.GetAvailability() {
	case contentv1.Availability_AVAILABILITY_UNSPECIFIED, contentv1.Availability_AVAILABILITY_VISIBLE:
		return core.StatusVisible
	}
	return core.StatusDeleted
}

// addAccount notes an account the record names, with its handle and name
// (id is used when the reference carries none). One without an ID, or with
// nothing to say about it, is left out.
func addAccount(it *core.Item, r *contentv1.AccountRef, id string) {
	if r == nil {
		return
	}
	if r.GetId() != "" {
		id = r.GetId()
	}
	if id == "" || r.GetHandle() == "" && r.GetDisplayName() == "" && r.GetUrl() == "" {
		return
	}
	platform := it.Platform
	if p := r.GetPlatform(); p != "" {
		platform = PlatformName(p)
	}
	for i, a := range it.Accounts {
		if a.ID == id { // the same account twice (the post's account and its author)
			it.Accounts[i] = core.Account{ID: id, Platform: platform, Handle: firstNonEmpty(r.GetHandle(), a.Handle),
				DisplayName: firstNonEmpty(r.GetDisplayName(), a.DisplayName), URL: firstNonEmpty(r.GetUrl(), a.URL)}
			return
		}
	}
	it.Accounts = append(it.Accounts, core.Account{ID: id, Platform: platform, Handle: r.GetHandle(),
		DisplayName: r.GetDisplayName(), URL: r.GetUrl()})
}

func accountName(a *contentv1.AccountRef) string {
	return firstNonEmpty(a.GetDisplayName(), a.GetHandle())
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// joinTexts joins the non-empty parts with blank lines, in order, and
// returns the mention spans as byte ranges of the joined text, each
// converted from its own unit (UTF-16, code points or bytes). A span that
// falls outside its part or cuts a character is dropped.
func joinTexts(parts ...*contentv1.Text) (string, []textnorm.Span) {
	var b strings.Builder
	var spans []textnorm.Span
	for _, p := range parts {
		t := p.GetText()
		if strings.TrimSpace(t) == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		base := b.Len()
		b.WriteString(t)
		for _, sp := range p.GetSpans() {
			if sp.GetType() != contentv1.SpanType_SPAN_TYPE_MENTION {
				continue
			}
			if s, ok := spanBytes(t, sp); ok {
				spans = append(spans, textnorm.Span{Start: base + s.Start, End: base + s.End})
			}
		}
	}
	return b.String(), spans
}

func spanBytes(text string, sp *contentv1.TextSpan) (textnorm.Span, bool) {
	off, n := int(sp.GetOffset()), int(sp.GetLength())
	switch sp.GetUnit() {
	case contentv1.OffsetUnit_OFFSET_UNIT_CODE_POINT:
		return textnorm.CodePointSpan(text, off, n)
	case contentv1.OffsetUnit_OFFSET_UNIT_BYTE:
		return textnorm.ByteSpan(text, off, n)
	default:
		// UTF-16 is the contract's default (Facebook and TikTok count so).
		return textnorm.UTF16Span(text, off, n)
	}
}

var platformNames = sync.OnceValue(func() map[string]string {
	var reg struct {
		Platforms []struct {
			Code string `yaml:"code"`
			Name string `yaml:"name"`
		} `yaml:"platforms"`
	}
	out := map[string]string{}
	if err := yaml.Unmarshal(contracts.PlatformsYAML, &reg); err != nil {
		return out
	}
	for _, p := range reg.Platforms {
		out[p.Code] = strings.ToLower(p.Name)
	}
	return out
})

// PlatformName is the name sb-analysis stores for a contract platform code
// ("fb" -> "facebook", from the contract's registry/platforms.yaml); an
// unknown code is kept as it is.
func PlatformName(code string) string {
	if n, ok := platformNames()[code]; ok {
		return n
	}
	return code
}

// bestCaptions picks the caption track used as the post's video transcript:
// the uploader's own captions first, then the platform's speech-to-text;
// among equals, the post's language first. Machine translations are never
// used: they aren't what was said.
func bestCaptions(tracks []*contentv1.CaptionTrack, lang string) *contentv1.CaptionTrack {
	rank := func(c *contentv1.CaptionTrack) int {
		r := 0
		switch c.GetSource() {
		case contentv1.CaptionSource_CAPTION_SOURCE_UPLOADER:
		case contentv1.CaptionSource_CAPTION_SOURCE_PLATFORM_ASR, contentv1.CaptionSource_CAPTION_SOURCE_UNSPECIFIED:
			r = 2
		default:
			return -1
		}
		if lang == "" || c.GetLanguage() != lang {
			r++
		}
		return r
	}
	var best *contentv1.CaptionTrack
	for _, c := range tracks {
		if strings.TrimSpace(c.GetText()) == "" || rank(c) < 0 {
			continue
		}
		if best == nil || rank(c) < rank(best) {
			best = c
		}
	}
	return best
}
