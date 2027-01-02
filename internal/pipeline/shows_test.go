package pipeline_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

func TestShown(t *testing.T) {
	post := &core.Item{MediaIDs: []string{"m2", "m1"}}
	file := func(id, kind, role, desc, speech string) store.PostMedia {
		return store.PostMedia{MediaID: id, Kind: kind, Role: role, Description: desc, Speech: speech}
	}
	captions := store.PostMedia{Speech: "ترجمة\n الفيديو"}
	for name, c := range map[string]struct {
		files []store.PostMedia
		want  []prompt.Shown
	}{
		"in the post's order, on one line": {[]store.PostMedia{file("m9", "image", "", "Nine.", ""), file("m1", "image", "", "One.", ""), file("m2", "photo", "content", "Two\n two.", "")},
			[]prompt.Shown{{Kind: "image", Desc: "Two two."}, {Kind: "image", Desc: "One."}, {Kind: "image", Desc: "Nine."}}},
		"no cover beside its video": {[]store.PostMedia{file("m1", "image", "cover", "Cover.", ""), file("m2", "video", "content", "Video.", "كلام")},
			[]prompt.Shown{{Kind: "video", Desc: "Video.", Speech: "كلام"}}},
		"the cover while the video isn't read": {[]store.PostMedia{file("m1", "image", "cover", "Cover.", "")}, []prompt.Shown{{Kind: "cover", Desc: "Cover."}}},
		"the same picture once":                {[]store.PostMedia{file("m1", "image", "", "One.", ""), file("m2", "image", "", "One.", "")}, []prompt.Shown{{Kind: "image", Desc: "One."}}},
		"captions when nobody wrote it down":   {[]store.PostMedia{file("m1", "video", "", "One.", ""), captions}, []prompt.Shown{{Kind: "video", Desc: "One.", Speech: "ترجمة الفيديو"}}},
		"no captions beside the speech":        {[]store.PostMedia{file("m1", "video", "", "One.", "كلام"), captions}, []prompt.Shown{{Kind: "video", Desc: "One.", Speech: "كلام"}}},
		"captions alone":                       {[]store.PostMedia{captions}, []prompt.Shown{{Kind: "video", Speech: "ترجمة الفيديو"}}},
		"nothing found":                        {[]store.PostMedia{file("m1", "image", "", "", "")}, nil},
	} {
		if got := pipeline.Shown(post, c.files, 900); len(got)+len(c.want) > 0 && !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// A post and its comments are read with what the post's picture shows, each
// behind its own setting, under the rules for what may leave the service.
func TestMediaContext(t *testing.T) {
	for name, c := range map[string]struct {
		comments, posts bool
		version         string
	}{"off": {version: prompt.PromptVersion}, "comments": {comments: true, version: prompt.PromptVersion + "+cmedia"},
		"posts": {posts: true, version: prompt.PromptVersion + "+pmedia"}, "both": {comments: true, posts: true, version: prompt.PromptVersion + "+media"}} {
		for _, short := range []bool{false, true} { // a short post goes on the comments' route
			t.Run(name+map[bool]string{true: ", short post"}[short], func(t *testing.T) {
				e := setup(t, func(cfg *config.Analysis) {
					cfg.MediaContext.Comments, cfg.MediaContext.Posts = c.comments, c.posts
					cfg.Privacy.MaskTaggedUsers, cfg.Privacy.MaskPII = true, true
					if short {
						cfg.Grouping.PostShortChars = 200
					} else {
						cfg.Grouping.PostShortChars = 0
					}
				})
				ctx := context.Background()
				var postReq, commentReq string
				e.primary.Fail = func(req provider.Request) error {
					if strings.Contains(req.User, `"kind":"post"`) {
						postReq = req.User
					} else {
						commentReq = req.User
					}
					return nil
				}
				p := post()
				p.Text = "مع علي حسن"
				p.RemoveSpans = []textnorm.Span{{Start: len("مع "), End: len(p.Text)}}
				p.MediaIDs = []string{"m1"}
				e.ingest(t, p, comment(1, "شكد سعره"))
				if _, err := e.s.DB.Exec(ctx, `INSERT INTO analysis.media_analyses (media_id, owner_content_id, platform, kind, analyzed_at, provider, model, prompt_version,
					taxonomy_version, description, text_in_image, result) VALUES ('m1', $1, 'facebook', 'image', now(), 'fake', 'm', 'p5', 't1', 'A phone by Zain Iraq.',
					'علي حسن 07701234567', '{}')`, p.ContentID); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					if err := e.p.SubmitBatches(ctx); err != nil {
						t.Fatal(err)
					}
					if err := e.p.PollBatches(ctx); err != nil {
						t.Fatal(err)
					}
				}
				if postReq == "" || commentReq == "" {
					t.Fatal("not both were asked about")
				}
				if got := strings.Contains(postReq, `"shows":[{"kind":"image","desc":"A phone by Zain Iraq."`); got != c.posts {
					t.Errorf("the post: %s", postReq)
				}
				if got := strings.Contains(postReq, `"hints":[{"id":"zain`); got != c.posts {
					t.Errorf("names shown are hinted at: %s", postReq)
				}
				if got := strings.Contains(commentReq, `post_shows: [{"kind":"image","desc":"A phone by Zain Iraq."`); got != c.comments {
					t.Errorf("the comment: %s", commentReq)
				}
				for _, req := range []string{postReq, commentReq} {
					if strings.Contains(req, "علي") || strings.Contains(req, "0770") {
						t.Errorf("a tagged person or a number goes out: %s", req)
					}
				}
				if n := e.count(t, `SELECT count(*) FROM analysis.analyses WHERE prompt_version = $1`, c.version); n != 2 {
					t.Errorf("%d readings recorded as %s", n, c.version)
				}
			})
		}
	}
}

// What the posts show fills a request as their texts do.
func TestShownLettersFillARequest(t *testing.T) {
	for _, on := range []bool{false, true} {
		e := setup(t, func(cfg *config.Analysis) {
			cfg.MediaContext.Posts, cfg.Grouping.PostShortChars, cfg.Grouping.MaxChars = on, 0, 700
		})
		ctx, asked := context.Background(), 0
		e.primary.Fail = func(provider.Request) error { asked++; return nil }
		for i, id := range []string{"fb:post:1", "fb:post:2"} {
			p := post()
			p.ContentID, p.Text = id, []string{"عرض", "خبر"}[i]
			e.ingest(t, p)
			if _, err := e.s.DB.Exec(ctx, `INSERT INTO analysis.media_analyses (media_id, owner_content_id, platform, kind, analyzed_at, provider, model, prompt_version,
				taxonomy_version, transcript, result) VALUES ($1, $1, 'facebook', 'video', now(), 'fake', 'm', 'p5', 't1', $2, '{}')`, id, strings.Repeat("كلام ", 80)); err != nil {
				t.Fatal(err)
			}
		}
		if err := e.p.SubmitBatches(ctx); err != nil {
			t.Fatal(err)
		}
		if err := e.p.PollBatches(ctx); err != nil {
			t.Fatal(err)
		}
		if want := map[bool]int{false: 1, true: 2}[on]; asked != want {
			t.Errorf("%v: %d requests, want %d", on, asked, want)
		}
	}
}
