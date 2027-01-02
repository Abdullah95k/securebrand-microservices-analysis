package adapter

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"
	mediav1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/media/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/topics"
)

// contractDir is the contract module this build uses (its samples come
// with it).
func contractDir(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/abdullah95k/securebrand-contracts").Output()
	if err != nil {
		t.Fatalf("contract module: %v", err)
	}
	return strings.TrimSpace(string(out))
}

func sample(t *testing.T, name string, m proto.Message) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(contractDir(t), "samples", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := protojson.Unmarshal(b, m); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// The contract's own samples pass through the mapping.
func TestContractSamples(t *testing.T) {
	var post contentv1.Post
	sample(t, "post.tt.json", &post)
	p := FromContractPost(&post)
	if p == nil || p.ContentID != post.GetEnvelope().GetId() || p.Platform != "tiktok" || p.Kind != core.KindPost ||
		p.SourceID != post.GetAccountId() || p.Version != post.GetEnvelope().GetVersion() || p.Version <= 0 || p.CreatedAt.IsZero() {
		t.Fatalf("post sample: %+v", p)
	}
	if want := accountName(post.GetAccount()); want == "" || p.SourceName != want {
		t.Fatalf("post account name %q, want %q", p.SourceName, want)
	}
	if p.Status != core.StatusVisible || p.Text == "" {
		t.Fatalf("post sample text/status: %q %q", p.Text, p.Status)
	}

	var reply contentv1.Comment
	sample(t, "comment.yt.json", &reply)
	c := FromContractComment(&reply)
	if c == nil || c.ContentID != reply.GetEnvelope().GetId() || c.Platform != "youtube" || c.ThreadID != reply.GetPostId() ||
		c.Depth != int(reply.GetDepth()) || c.Version <= 0 {
		t.Fatalf("comment sample: %+v", c)
	}
	if reply.GetDepth() > 0 && (c.Kind != core.KindReply || c.ParentID != reply.GetParentCommentId()) {
		t.Fatalf("reply sample: kind %s parent %s", c.Kind, c.ParentID)
	}
	if !reply.GetAuthor().GetHidden() && c.AuthorID != reply.GetAuthor().GetAccount().GetId() {
		t.Fatalf("author %q", c.AuthorID)
	}

	// A partial deletion marks the item gone; it is never an edit.
	var del contentv1.Comment
	sample(t, "comment.fb.deleted.json", &del)
	if !del.GetEnvelope().GetPartial() {
		t.Fatal("the deleted sample is no longer partial")
	}
	d := FromContractComment(&del)
	if d == nil || d.Status != core.StatusDeleted || d.Text != "" || d.Platform != "facebook" {
		t.Fatalf("deleted sample: %+v", d)
	}
}

func text(s string, spans ...*contentv1.TextSpan) *contentv1.Text {
	return &contentv1.Text{Text: s, Spans: spans}
}

func mention(off, n int32, unit contentv1.OffsetUnit) *contentv1.TextSpan {
	return &contentv1.TextSpan{Type: contentv1.SpanType_SPAN_TYPE_MENTION, Offset: off, Length: n, Unit: unit}
}

// Title, text and description join in that order; each part's mention
// spans are converted from their own unit and shifted to the joined text.
func TestJoinTextsAndSpanUnits(t *testing.T) {
	title := text("🔥 Zed", mention(3, 3, contentv1.OffsetUnit_OFFSET_UNIT_UTF16)) // the emoji is 2 UTF-16 units
	body := text("مرحبا Ali", mention(6, 3, contentv1.OffsetUnit_OFFSET_UNIT_CODE_POINT))
	desc := text("by Bo", mention(3, 2, contentv1.OffsetUnit_OFFSET_UNIT_BYTE),
		&contentv1.TextSpan{Type: contentv1.SpanType_SPAN_TYPE_HASHTAG, Offset: 0, Length: 2}, // not a mention
		mention(4, 9, contentv1.OffsetUnit_OFFSET_UNIT_BYTE))                                  // outside the part: dropped
	got, spans := joinTexts(title, text("  "), body, desc)
	if got != "🔥 Zed\n\nمرحبا Ali\n\nby Bo" {
		t.Fatalf("joined %q", got)
	}
	var names []string
	for _, sp := range spans {
		names = append(names, got[sp.Start:sp.End])
	}
	if strings.Join(names, ",") != "Zed,Ali,Bo" {
		t.Fatalf("spans %v -> %v", spans, names)
	}
	// A byte span cutting a character is dropped.
	if _, sp := joinTexts(text("مرحبا", mention(1, 2, contentv1.OffsetUnit_OFFSET_UNIT_BYTE))); len(sp) != 0 {
		t.Fatalf("a span cutting a character was kept: %v", sp)
	}
}

func TestContractPartialAndHiddenAuthor(t *testing.T) {
	env := &contentv1.Envelope{Id: "fb:comment:7", Platform: "fb", Version: 3, Partial: true, ObservedAt: timestamppb.Now()}
	// A partial update of something else (counts) is ignored.
	if it := FromContractComment(&contentv1.Comment{Envelope: env, PostId: "fb:post:1", AccountId: "fb:account:1"}); it != nil {
		t.Fatalf("a partial update became an item: %+v", it)
	}
	env.Partial = false
	it := FromContractComment(&contentv1.Comment{Envelope: env, PostId: "fb:post:1", AccountId: "fb:account:1",
		Author: &contentv1.Author{Hidden: true, Account: &contentv1.AccountRef{Id: "fb:account:9"}}, Text: text("hello")})
	if it == nil || it.AuthorID != "" || it.AuthorKey != nil || it.Text != "hello" || it.Version != 3 {
		t.Fatalf("hidden author: %+v", it)
	}
}

// A YouTube post that came with its title alone says so: its description comes
// later, or never.
func TestTitleOnly(t *testing.T) {
	for name, c := range map[string]struct {
		platform           string
		title, text, about *contentv1.Text
		want               bool
	}{
		"a title alone":     {"yt", text("عنوان"), nil, nil, true},
		"an empty rest":     {"yt", text("عنوان"), nil, text(""), true},
		"with its own text": {"yt", text("عنوان"), nil, text("وصف"), false},
		"no title either":   {"yt", nil, nil, nil, false},
		"another platform":  {"fb", text("عنوان"), nil, nil, false},
		"a post's text":     {"yt", nil, text("منشور"), nil, false},
	} {
		it := FromContractPost(&contentv1.Post{Envelope: &contentv1.Envelope{Id: c.platform + ":post:1", Platform: c.platform, Version: 1, ObservedAt: timestamppb.Now()},
			AccountId: c.platform + ":account:2", Title: c.title, Text: c.text, Description: c.about})
		if it == nil || it.TitleOnly != c.want {
			t.Errorf("%s: %+v", name, it)
		}
	}
}

// A post from Instagram's list says that more of it comes, unless the list
// showed as many files as the post has. One from its own page never does.
func TestMoreFiles(t *testing.T) {
	for name, c := range map[string]struct {
		reason string
		count  any
		files  int
		want   bool
	}{
		"fewer than it has":  {"list_only", 5, 1, true},
		"none of them":       {"list_only", 2, 0, true},
		"no number":          {"list_only", nil, 1, true},
		"no number as such":  {"list_only", "5", 5, true},
		"as many as it has":  {"list_only", 1, 1, false},
		"from its page":      {"", 5, 1, false},
		"partial otherwise":  {"login_wall", 5, 1, false},
		"from its page, all": {"", nil, 3, false},
	} {
		p := &contentv1.Post{Envelope: &contentv1.Envelope{Id: "ig:post:1", Platform: "ig", Version: 1, ObservedAt: timestamppb.Now()},
			AccountId: "ig:account:2", Text: text("صورة"), Coverage: &contentv1.ItemCoverage{Reason: c.reason}}
		if c.count != nil {
			var err error
			if p.Extras, err = structpb.NewStruct(map[string]any{"ig.media_count": c.count}); err != nil {
				t.Fatal(err)
			}
		}
		for i := range c.files {
			p.Media = append(p.Media, &contentv1.MediaRef{MediaId: fmt.Sprintf("ig:media:%d", i)})
		}
		if it := FromContractPost(p); it == nil || it.More != c.want || len(it.MediaIDs) != c.files {
			t.Errorf("%s: %+v", name, it)
		}
	}
}

// The files of the post that one shares are kept apart from its own.
func TestSharedFiles(t *testing.T) {
	p := &contentv1.Post{Envelope: &contentv1.Envelope{Id: "fb:post:1", Platform: "fb", Version: 1, ObservedAt: timestamppb.Now()},
		AccountId: "fb:account:2", Text: text("شاهدوا"), Media: []*contentv1.MediaRef{{MediaId: "fb:media:own"}},
		Reshare: &contentv1.Reshare{Media: []*contentv1.MediaRef{{MediaId: "fb:media:theirs"}, {}}}}
	it := FromContractPost(p)
	if it == nil || !slices.Equal(it.MediaIDs, []string{"fb:media:own"}) || !slices.Equal(it.SharedMediaIDs, []string{"fb:media:theirs"}) {
		t.Fatalf("%+v", it)
	}
	if got := it.Files(); !slices.Equal(got, []string{"own", "theirs"}) {
		t.Errorf("files %v", got)
	}
}

// A comment of a light reading says what was taken; the others, and a partial
// record, say nothing.
func TestSelection(t *testing.T) {
	for sel, want := range map[contentv1.CommentSelection]string{
		contentv1.CommentSelection_COMMENT_SELECTION_UNSPECIFIED: "",
		contentv1.CommentSelection_COMMENT_SELECTION_TOP:         "top",
		contentv1.CommentSelection_COMMENT_SELECTION_NEWEST:      "newest",
		7: "7", // one that a later contract adds is no fair draw either
	} {
		it := FromContractComment(&contentv1.Comment{Envelope: &contentv1.Envelope{Id: "ig:comment:1", Platform: "ig", Version: 1, ObservedAt: timestamppb.Now()},
			PostId: "ig:post:1", AccountId: "ig:account:2", Text: text("تعليق"), Selection: sel})
		if it == nil || it.Selection != want {
			t.Errorf("%v: %+v, want %q", sel, it, want)
		}
	}
}

func TestDecodeContractAndFB(t *testing.T) {
	d := NewDecoder([]string{"fb", "content"})
	if len(d.ItemTopics()) != 5 || len(d.ContentTopics()) != 4 || len(d.MediaTopics()) != 3 {
		t.Fatalf("topics %v %v %v", d.ItemTopics(), d.ContentTopics(), d.MediaTopics())
	}
	b, _ := proto.Marshal(&contentv1.Post{Envelope: &contentv1.Envelope{Id: "tt:post:1", Platform: "tt", Version: 1,
		ObservedAt: timestamppb.Now()}, AccountId: "tt:account:2", Text: text("hi")})
	evs, err := d.Decode(topics.ContentPost, b)
	if err != nil || len(evs) != 1 || evs[0].Item.ContentID != "tt:post:1" {
		t.Fatalf("decode %v %v", evs, err)
	}
	if _, err := d.Decode(topics.ContentComment, mustMarshal(&contentv1.Comment{})); err == nil {
		t.Fatal("a comment without envelope.id accepted")
	}
	if PlatformName("yt") != "youtube" || PlatformName("zz") != "zz" {
		t.Fatal("platform names from the contract's registry")
	}
}

// TestContractMediaSample maps the contract's own media_ready sample: a
// TikTok cover image.
func TestContractMediaSample(t *testing.T) {
	var m mediav1.MediaReady
	sample(t, "media_ready.tt.json", &m)
	j := FromContractMediaReady(&m)
	if j.MediaID != "tt:media:00000000-0000-5000-8000-000000000001" || j.OwnerContentID != "tt:post:7400000000000000001" || j.OwnerKind != "post" ||
		j.SourceID != "tt:account:7000000000000000001" || j.Platform != "tiktok" || j.Kind != "image" || j.Role != "cover" ||
		j.Bucket != "media" || j.Key != "tt/00/00/cover.jpeg" || j.Size != 430000 || j.Attempt != 1 || j.IsVideo() ||
		j.Sha256 != "aa00000000000000000000000000000000000000000000000000000000000001" || j.AckFormat != core.AckContract ||
		j.DeleteAfter.IsZero() {
		t.Fatalf("job %+v", j)
	}
}

func TestDecodeContractMedia(t *testing.T) {
	d := NewDecoder([]string{"content"})
	b, _ := proto.Marshal(&mediav1.MediaReady{EventId: "e1", MediaId: "fb:media:1", Platform: "fb",
		Type: contentv1.MediaType_MEDIA_TYPE_VIDEO, Role: contentv1.MediaRole_MEDIA_ROLE_PROFILE_PICTURE,
		Object: &mediav1.StorageObject{Bucket: "b", Key: "k", Sha256: "ABC"}})
	evs, err := d.Decode(topics.ContentMediaReady, b)
	if err != nil || len(evs) != 1 || evs[0].Media == nil || evs[0].Media.Kind != "video" || evs[0].Media.Role != "profile_picture" ||
		!evs[0].Media.IsVideo() || evs[0].Media.Sha256 != "abc" {
		t.Fatalf("ready %v %v", evs, err)
	}
	b, _ = proto.Marshal(&mediav1.MediaReady{MediaId: "fb:media:1"})
	if _, err := d.Decode(topics.ContentMediaReady, b); err == nil {
		t.Fatal("a media announcement without event_id was accepted")
	}
	b, _ = proto.Marshal(&mediav1.MediaDeleted{EventId: "e2", MediaId: "fb:media:1", Reason: mediav1.DeleteReason_DELETE_REASON_EXPIRED})
	evs, err = d.Decode(topics.ContentMediaDeleted, b)
	if err != nil || len(evs) != 1 || evs[0].MediaGone == nil || *evs[0].MediaGone != (core.MediaGone{MediaID: "fb:media:1", Reason: "expired"}) {
		t.Fatalf("deleted %v %v", evs, err)
	}
	b, _ = proto.Marshal(&mediav1.MediaDeleted{EventId: "e3", MediaId: "ig:media:2", Platform: "ig", Reason: mediav1.DeleteReason_DELETE_REASON_NEVER_STORED})
	evs, err = d.Decode(topics.ContentMediaDeleted, b)
	if err != nil || len(evs) != 1 || evs[0].MediaGone == nil || *evs[0].MediaGone != (core.MediaGone{MediaID: "ig:media:2", Platform: "instagram", Reason: core.NeverStored}) {
		t.Fatalf("never stored %v %v", evs, err)
	}
}

func TestBestCaptions(t *testing.T) {
	tr := func(lang string, src contentv1.CaptionSource, text string) *contentv1.CaptionTrack {
		return &contentv1.CaptionTrack{Language: lang, Source: src, Text: text}
	}
	up, asr, mt := contentv1.CaptionSource_CAPTION_SOURCE_UPLOADER, contentv1.CaptionSource_CAPTION_SOURCE_PLATFORM_ASR,
		contentv1.CaptionSource_CAPTION_SOURCE_MACHINE_TRANSLATION
	for name, c := range map[string]struct {
		tracks []*contentv1.CaptionTrack
		lang   string
		want   string
	}{
		"uploader over asr":        {[]*contentv1.CaptionTrack{tr("ar", asr, "asr"), tr("ar", up, "up")}, "ar", "up"},
		"post's language first":    {[]*contentv1.CaptionTrack{tr("en", up, "en"), tr("ar", up, "ar")}, "ar", "ar"},
		"uploader in another lang": {[]*contentv1.CaptionTrack{tr("ar", asr, "asr-ar"), tr("en", up, "up-en")}, "ar", "up-en"},
		"never a translation":      {[]*contentv1.CaptionTrack{tr("ar", mt, "mt")}, "ar", ""},
		"empty text skipped":       {[]*contentv1.CaptionTrack{tr("ar", up, "  "), tr("ar", asr, "asr")}, "ar", "asr"},
		"none":                     {nil, "ar", ""},
	} {
		got := bestCaptions(c.tracks, c.lang)
		if got.GetText() != c.want {
			t.Errorf("%s: %q, want %q", name, got.GetText(), c.want)
		}
	}
	// The contract's TikTok sample carries the platform's ASR captions.
	var p contentv1.Post
	sample(t, "post.tt.json", &p)
	it := FromContractPost(&p)
	if it.Captions != "example subtitle text" || it.CaptionsLang != "ar" || it.CaptionsSource != "platform_asr" {
		t.Fatalf("sample captions %q %q %q", it.Captions, it.CaptionsLang, it.CaptionsSource)
	}
}

// TestContractBackfillMode: a post or comment the collector sends from a
// backfill (provenance.mode CRAWL_MODE_BACKFILL) is marked so; live modes
// and records without provenance aren't.
func TestContractBackfillMode(t *testing.T) {
	for mode, want := range map[contentv1.CrawlMode]bool{
		contentv1.CrawlMode_CRAWL_MODE_BACKFILL:    true,
		contentv1.CrawlMode_CRAWL_MODE_INCREMENTAL: false,
		contentv1.CrawlMode_CRAWL_MODE_UNSPECIFIED: false,
	} {
		env := &contentv1.Envelope{Id: "fb:comment:7", Platform: "fb", Version: 1, ObservedAt: timestamppb.Now(),
			Provenance: &contentv1.Provenance{Mode: mode, Acquisition: contentv1.Acquisition_ACQUISITION_IMPORT}}
		c := FromContractComment(&contentv1.Comment{Envelope: env, PostId: "fb:post:1", AccountId: "fb:account:1", Text: text("hello")})
		penv := proto.Clone(env).(*contentv1.Envelope)
		penv.Id = "fb:post:1"
		p := FromContractPost(&contentv1.Post{Envelope: penv, AccountId: "fb:account:1", Text: text("hello")})
		if c == nil || p == nil || c.Backfill != want || p.Backfill != want {
			t.Errorf("%v: comment %+v, post %+v; want backfill %v", mode, c, p, want)
		}
	}
	env := &contentv1.Envelope{Id: "fb:comment:8", Platform: "fb", Version: 1, ObservedAt: timestamppb.Now()}
	if c := FromContractComment(&contentv1.Comment{Envelope: env, PostId: "fb:post:1", AccountId: "fb:account:1", Text: text("hi")}); c == nil || c.Backfill {
		t.Errorf("no provenance: %+v", c)
	}
}

// TestContractAccountsByName: a record's accounts keep their handles and
// names (the owner, 20 Dec 2026): a post's account and author, the accounts
// it mentions, tags or has as co-authors, and a comment's author. A hidden
// author, or a reference that says nothing but an ID, adds none.
func TestContractAccountsByName(t *testing.T) {
	env := &contentv1.Envelope{Id: "ig:post:1", Platform: "ig", Version: 1, ObservedAt: timestamppb.Now()}
	p := FromContractPost(&contentv1.Post{Envelope: env, AccountId: "ig:account:1", Text: text("hello"),
		Account:  &contentv1.AccountRef{Handle: "page.one", DisplayName: "Page One", Url: "https://example.invalid/page.one"},
		Author:   &contentv1.AccountRef{Id: "ig:account:1", DisplayName: "Page One (new)"},
		Mentions: []*contentv1.AccountRef{{Id: "ig:account:2", Handle: "mentioned"}, {Id: "ig:account:3"}},
		Tagged:   []*contentv1.AccountRef{{Id: "tt:account:4", Platform: "tt", Handle: "tagged"}},
	})
	want := []core.Account{
		{ID: "ig:account:1", Platform: "instagram", Handle: "page.one", DisplayName: "Page One (new)", URL: "https://example.invalid/page.one"},
		{ID: "ig:account:2", Platform: "instagram", Handle: "mentioned"},
		{ID: "tt:account:4", Platform: "tiktok", Handle: "tagged"},
	}
	if !slices.Equal(p.Accounts, want) {
		t.Fatalf("post accounts:\n%+v\nwant\n%+v", p.Accounts, want)
	}
	cenv := &contentv1.Envelope{Id: "ig:comment:5", Platform: "ig", Version: 1, ObservedAt: timestamppb.Now()}
	c := FromContractComment(&contentv1.Comment{Envelope: cenv, PostId: "ig:post:1", AccountId: "ig:account:1", Text: text("hi"),
		Author: &contentv1.Author{Account: &contentv1.AccountRef{Id: "ig:account:6", Handle: "commenter", DisplayName: "A Commenter"}}})
	if !slices.Equal(c.Accounts, []core.Account{{ID: "ig:account:6", Platform: "instagram", Handle: "commenter", DisplayName: "A Commenter"}}) {
		t.Fatalf("comment accounts: %+v", c.Accounts)
	}
	cenv.Id = "ig:comment:7"
	h := FromContractComment(&contentv1.Comment{Envelope: cenv, PostId: "ig:post:1", AccountId: "ig:account:1", Text: text("hi"),
		Author: &contentv1.Author{Hidden: true, Account: &contentv1.AccountRef{Id: "ig:account:8", Handle: "hidden"}}})
	if len(h.Accounts) != 0 {
		t.Fatalf("a hidden author's account kept: %+v", h.Accounts)
	}
}
