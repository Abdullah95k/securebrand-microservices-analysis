package pipeline_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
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

// Facebook's posts name "fb:media:<id>" what its files call "<id>".
func TestShownOrderFacebook(t *testing.T) {
	post := &core.Item{MediaIDs: []string{"fb:media:b", "fb:media:a"}}
	got := pipeline.Shown(post, []store.PostMedia{{MediaID: "a", Kind: "image", Description: "Second."}, {MediaID: "b", Kind: "image", Description: "First."}}, 900)
	if len(got) != 2 || got[0].Desc != "First." {
		t.Errorf("%+v", got)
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
					cfg.MediaContext.CommentsSpeech = 0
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
				if got := strings.Contains(postReq, `"shows_hints":[{"id":"zain`); got != c.posts || strings.Contains(postReq, `"hints":[{"id":"zain`) {
					t.Errorf("names shown are hinted at, apart from those of the text: %s", postReq)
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

// With comments_speech only the comments under a video in which enough is said
// are asked about with what the post shows. Every other request, a post's as
// well, is letter for letter the one sent without the setting, and its reading is
// recorded so, also when its batch comes back after the setting was changed.
func TestCommentsUnderSpeech(t *testing.T) {
	said := strings.Repeat("كلام ", 20) // 99 letters
	for name, c := range map[string]struct{ posts, short, threads bool }{"comments alone": {}, "short posts": {short: true}, "with posts": {posts: true}, "several posts a request": {threads: true}} {
		t.Run(name, func(t *testing.T) {
			type asked struct{ system, schema, user string }
			read := map[bool]map[string]asked{}
			for _, on := range []bool{false, true} {
				read[on] = map[string]asked{}
				e := setup(t, func(cfg *config.Analysis) {
					cfg.MediaContext.Comments, cfg.MediaContext.Posts = on, c.posts
					if cfg.Grouping.PostShortChars = 0; c.short {
						cfg.Grouping.PostShortChars = 200
					}
					if c.threads {
						cfg.Grouping.PackItems = 40
					}
				})
				ctx := context.Background()
				e.primary.Fail = func(req provider.Request) error {
					schema, err := json.Marshal(req.Schema)
					if err != nil {
						t.Error(err)
					}
					for _, of := range []string{"صوت", "صورة", "همس", "ترجمة", "وحده", "منشور"} {
						if strings.Contains(req.User, "تعليق "+of) || of == "منشور" && strings.Contains(req.User, `"kind":"post"`) {
							read[on][of] = asked{req.System, string(schema), req.User}
						}
					}
					return nil
				}
				// A video with speech, a picture, a video with a few words, one with the
				// platform's captions, and a post without a file.
				for i, x := range []struct{ of, kind, speech, captions string }{{"صوت", "video", said, ""}, {"صورة", "image", "", ""}, {"همس", "video", "كلمة قصيرة", ""},
					{"ترجمة", "video", "", said}, {"وحده", "", "", ""}} {
					p, a := post(), comment(1+i, "تعليق "+x.of)
					p.ContentID, p.Text, p.Captions = fmt.Sprintf("fb:post:%d", 1+i), "خبر رقم "+x.of, x.captions
					a.ThreadID, a.ParentID = p.ContentID, p.ContentID
					e.ingest(t, p, a)
					if x.kind == "" {
						continue
					}
					if _, err := e.s.DB.Exec(ctx, `INSERT INTO analysis.media_analyses (media_id, owner_content_id, platform, kind, analyzed_at, provider, model, prompt_version,
						taxonomy_version, description, transcript, result) VALUES ($1, $1, 'facebook', $2, now(), 'fake', 'm', 'p5', 't1', 'A street.', $3, '{}')`, p.ContentID, x.kind, x.speech); err != nil {
						t.Fatal(err)
					}
				}
				if err := e.p.SubmitBatches(ctx); err != nil {
					t.Fatal(err)
				}
				e.p.Cfg.MediaContext.Comments = false // it goes off while the batch is away
				for _, step := range []func(context.Context) error{e.p.PollBatches, e.p.SubmitBatches, e.p.PollBatches} {
					if err := step(ctx); err != nil {
						t.Fatal(err)
					}
				}
				rows, err := e.s.DB.Query(ctx, `SELECT content_id, prompt_version, coalesce(media_seen, -1) FROM analysis.analyses WHERE is_current ORDER BY content_id`)
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				var id, version string
				var seen int
				if _, err := pgx.ForEachRow(rows, []any{&id, &version, &seen}, func() error {
					got = append(got, fmt.Sprintf("%s %s %d", strings.TrimPrefix(id, "fb:"), strings.TrimPrefix(version, prompt.PromptVersion), seen))
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				plain, with := "", "+cmedia"
				if c.threads {
					plain, with = "+threads", "+threads+cmedia"
				}
				if c.posts {
					plain, with = "+pmedia", "+media"
				}
				var want []string
				for i := 1; i <= 5; i++ {
					switch {
					case on && (i == 1 || i == 4):
						want = append(want, fmt.Sprintf("comment:%d %s 1", i, with))
					case on && c.threads: // in the same request, whose instructions speak of it
						want = append(want, fmt.Sprintf("comment:%d %s 0", i, with))
					default:
						want = append(want, fmt.Sprintf("comment:%d %s -1", i, plain))
					}
				}
				for i := 1; i <= 5; i++ {
					n := -1
					if c.posts {
						n = map[bool]int{true: 1}[i < 5]
					}
					want = append(want, fmt.Sprintf("post:%d %s %d", i, plain, n))
				}
				if !slices.Equal(got, want) {
					t.Errorf("on %v: recorded\n%s\nwant\n%s", on, strings.Join(got, "\n"), strings.Join(want, "\n"))
				}
			}
			for of, was := range read[false] {
				now := read[true][of]
				switch of {
				case "صوت", "ترجمة":
					if !strings.Contains(now.user, `post_shows: [{"kind":"video","desc":"A street.","speech":"كلام`) || now.system == was.system {
						t.Errorf("%s: isn't told what is said: %s", of, now.user)
					}
				case "منشور":
					if now != was {
						t.Errorf("a post is asked about otherwise:\n%s\nbefore\n%s", now.user, was.user)
					}
				default:
					if c.threads {
						if n := strings.Count(now.user, "post_shows"); n != 2 {
							t.Errorf("%d of five posts show something, want the two with speech: %s", n, now.user)
						}
					} else if now != was {
						t.Errorf("%s: another request:\n%s\nbefore\n%s", of, now.user, was.user)
					}
				}
			}
			if len(read[false]) != 6 || len(read[true]) != 6 {
				t.Errorf("not all were asked about: %d and %d", len(read[false]), len(read[true]))
			}
		})
	}
}

// The speech is written down while the first model refuses the comment: the other
// one is told of it, and the reading says so.
func TestSpeechBeforeTheFallback(t *testing.T) {
	e := setup(t, func(cfg *config.Analysis) {
		cfg.MediaContext.Comments = true
		r := cfg.Routes[core.RouteComment]
		r.Lane, r.FallbackProvider, r.FallbackModel = core.LaneRealtime, "fallback", "fallback-model"
		cfg.Routes[core.RouteComment] = r
	})
	ctx := context.Background()
	e.primary.Refuse = func(req provider.Request) bool {
		if strings.Contains(req.User, "post_shows") {
			t.Error("the first one is told already")
		}
		if _, err := e.s.DB.Exec(ctx, `INSERT INTO analysis.media_analyses (media_id, owner_content_id, platform, kind, analyzed_at, provider, model, prompt_version,
			taxonomy_version, transcript, result) VALUES ('m1', 'fb:post:1', 'facebook', 'video', now(), 'fake', 'm', 'p5', 't1', $1, '{}')`, strings.Repeat("كلام ", 20)); err != nil {
			t.Error(err)
		}
		return true
	}
	e.ingest(t, comment(1, "تهديد"))
	if _, err := e.s.Ingest(ctx, []*core.Item{post()}, func(*core.Item) store.Plan {
		return store.Plan{Route: core.RoutePost, Lane: core.LaneBatch, Priority: core.PriorityNormal, Read: core.ReadPost}
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.p.RealtimeOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, `SELECT count(*) FROM analysis.analyses WHERE content_id = 'fb:comment:1' AND fallback AND media_seen = 1 AND prompt_version = $1`, prompt.PromptVersion+"+cmedia"); n != 1 {
		t.Errorf("%d readings say what the other model was told", n)
	}
}

// A name that only a post's pictures and videos show doesn't count as one of its
// text, here and on the topic.
func TestNamesSayWhereTheyStand(t *testing.T) {
	for _, on := range []bool{false, true} {
		for _, short := range []bool{false, true} { // on the posts' route, or beside comments
			e := setup(t, func(cfg *config.Analysis) {
				cfg.MediaContext.Posts, cfg.MediaContext.Comments, cfg.MediaContext.WithoutText = on, on, on
				if cfg.Grouping.PostShortChars = 0; short {
					cfg.Grouping.PostShortChars = 200
				}
			})
			ctx := context.Background()
			e.p.SetEntities(entities.New([]entities.Entity{{ID: "zain", Name: "Zain", Type: "brand"}, {ID: "korek", Name: "Korek", Type: "brand"}, {ID: "asia", Name: "Asiacell", Type: "brand"}},
				[]entities.Alias{{EntityID: "zain", Alias: "زين"}, {EntityID: "korek", Alias: "كورك"}, {EntityID: "asia", Alias: "اسياسيل"}}, nil))
			p, other := post(), post()
			p.SourceName, p.Text, p.MediaIDs = "", "عرض من زين", []string{"m1", "m2"}
			other.ContentID, other.SourceName, other.Text = "fb:post:2", "", "خبر عن كورك"
			c := comment(1, "اسياسيل احسن من زين")
			e.ingest(t, p, other, c)
			for _, m := range [][3]string{{"m1", "image", "زين و اسياسيل"}, {"m2", "video", "اسياسيل وكورك"}} {
				if _, err := e.s.DB.Exec(ctx, `INSERT INTO analysis.media_analyses (media_id, owner_content_id, platform, kind, analyzed_at, provider, model, prompt_version,
					taxonomy_version, text_in_image, result) VALUES ($1, $2, 'facebook', $3, now(), 'fake', 'm', 'p5', 't1', $4, '{}')`, m[0], p.ContentID, m[1], m[2]); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err := e.p.SubmitBatches(ctx); err != nil {
					t.Fatal(err)
				}
				if err := e.p.PollBatches(ctx); err != nil {
					t.Fatal(err)
				}
			}
			var got string
			if err := e.s.DB.QueryRow(ctx, `SELECT string_agg(content_id || ' ' || entity_id || ' ' || origin, ', ' ORDER BY content_id, entity_id)
				FROM analysis.entity_mentions WHERE content_id LIKE 'fb:post:%'`).Scan(&got); err != nil {
				t.Fatal(err)
			}
			want := "fb:post:1 zain text, fb:post:2 korek text"
			if on {
				want = "fb:post:1 asia image, fb:post:1 korek video, fb:post:1 zain text, fb:post:2 korek text"
			}
			if got != want {
				t.Errorf("on %v, short %v: %s", on, short, got)
			}
			if n := e.count(t, `SELECT count(*) FROM analysis.entity_mentions WHERE content_id = $1 AND origin <> 'text'`, c.ContentID); n != 0 {
				t.Errorf("on %v, short %v: %d of a comment's own names aren't its text's", on, short, n)
			}
			if n := e.count(t, `SELECT count(*) FROM analysis.analyses WHERE content_id = $1 AND result::text LIKE '%"origin": "video"%'`, p.ContentID); n != map[bool]int{true: 1}[on] {
				t.Errorf("on %v, short %v: %d stored readings say it", on, short, n)
			}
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
