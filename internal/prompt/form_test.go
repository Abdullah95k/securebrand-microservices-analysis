package prompt

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
)

// TestForm: every part changes the instructions where it says so, and with none
// of them nothing differs from before.
func TestForm(t *testing.T) {
	tx := tax(t)
	plain := TextSystem(tx, Form{IDs: TopicIDsTopics})
	if plain != textInstructions+tx.Prompt() {
		t.Error("the instructions changed without a part that is on")
	}
	both := Form{CommentMedia: true, PostMedia: true}
	for _, c := range append([][2]string{threadsChange, namesHead, both.shownChange()}, skipChanges...) {
		if n := strings.Count(plain, c[0]); n != 1 {
			t.Errorf("%d times in the instructions: %q", n, c[0])
		}
	}
	for _, c := range []struct {
		f              Form
		prompt, schema string
		changes        [][2]string
	}{
		{Form{}, PromptVersion, SchemaVersion, nil},
		{Form{ShortNames: true}, PromptVersion + "+names", SchemaVersion, [][2]string{namesHead}},
		{Form{SkipEmpty: true}, PromptVersion + "+skip", SchemaVersion + "+skip", skipChanges},
		{Form{Threads: true}, PromptVersion + "+threads", SchemaVersion, [][2]string{threadsChange}},
		{Form{ShortNames: true, SkipEmpty: true, Threads: true}, PromptVersion + "+names+skip+threads", SchemaVersion + "+skip",
			append([][2]string{namesHead, threadsChange}, skipChanges...)},
		{Form{CommentMedia: true}, PromptVersion + "+cmedia", SchemaVersion, nil},
		{Form{PostMedia: true}, PromptVersion + "+pmedia", SchemaVersion, nil},
		{Form{Threads: true, CommentMedia: true, PostMedia: true}, PromptVersion + "+threads+media", SchemaVersion, [][2]string{threadsChange}},
		{Form{CommentMedia: true, PostMedia: true, Named: true}, PromptVersion + "+media+named", SchemaVersion + "+named", nil},
	} {
		if p, s := c.f.PromptVersion(), c.f.SchemaVersion(); p != c.prompt || s != c.schema {
			t.Errorf("%+v is recorded as %s/%s, want %s/%s", c.f, p, s, c.prompt, c.schema)
		}
		sys := TextSystem(tx, c.f)
		for _, ch := range c.changes {
			if strings.Contains(sys, ch[0]) || !strings.Contains(sys, ch[1]) {
				t.Errorf("%+v doesn't say %q", c.f, ch[1])
			}
		}
		if got, want := strings.Contains(sys, shownComments), c.f.CommentMedia; got != want || strings.Contains(sys, shownPosts) != c.f.PostMedia ||
			strings.Contains(sys, shownHead) != (c.f.CommentMedia || c.f.PostMedia) ||
			strings.Contains(sys, shownNames) != (c.f.PostMedia && !c.f.Named) || strings.Contains(sys, shownNamed) != c.f.Named {
			t.Errorf("%+v: what is said about pictures and videos", c.f)
		}
		if !strings.Contains(SingleSystem(sys), "Check every item for each of these") {
			t.Errorf("%+v: the signals aren't asked one by one", c.f)
		}
	}
}

// TestNamed: a post's answer has a line for each name of our list in its text.
// What the post is about counts as an entity, the rest only as answered.
func TestNamed(t *testing.T) {
	f := Form{IDs: TopicIDsTopics, CommentMedia: true, PostMedia: true, Named: true}
	_, raw := decode(t, TextSchema(tax(t), true, f))
	if at := strings.Index(raw, `"named":{`); at < 0 || at > strings.Index(raw, `"ents":{`) {
		t.Errorf("the names don't come before the other entities: %s", raw)
	}
	// Comments aren't asked, and nobody else's schema changes.
	for name, s := range map[string]map[string]any{"comments": TextSchema(tax(t), false, f), "without": TextSchema(tax(t), true, Form{PostMedia: true})} {
		if _, raw := decode(t, s); strings.Contains(raw, `"named"`) {
			t.Errorf("%s: asked about each name", name)
		}
	}

	reg := entities.New([]entities.Entity{{ID: "a", Name: "Alpha", Type: "brand"}, {ID: "b", Name: "Beta", Type: "place"}, {ID: "c", Name: "Gamma", Type: "brand"}}, nil, nil)
	answer := `{"items":[{"i":0,"lng":"ar-iq","sent":"neutral","score":0,"conf":80,
		"named":[{"id":"a","about":true,"sent":"negative","score":-60,"aspect":"service"},{"id":"b","about":false,"sent":"neutral","score":0,"aspect":"other"},
			{"id":"b","about":false,"sent":"neutral","score":0,"aspect":"other"},{"id":"nobody","about":true,"sent":"neutral","score":0,"aspect":"other"}],
		"ents":[{"name":"Alpha","type":"brand","id":"a","sent":"positive","score":50,"aspect":"price"},{"name":"Gamma","type":"brand","id":"c","sent":"neutral","score":0,"aspect":"other"}],
		"topics":["other"],"kw":[],"new_topics":[],"intent":"other","emotion":"none","tox":"none","flags":[],"ppl":0}]}`
	got, missing, p, err := ParseText(answer, []int{0}, tax(t), reg)
	if err != nil || len(missing) != 0 {
		t.Fatal(err, missing)
	}
	r := got[0]
	if len(r.Entities) != 2 || r.Entities[0].ID != "a" || r.Entities[0].Sentiment != "negative" || r.Entities[0].Score != -0.6 || r.Entities[1].ID != "c" {
		t.Errorf("entities %+v", r.Entities)
	}
	if !slices.Equal(r.NotAbout, []string{"b"}) || p.FixedValues != 1 {
		t.Errorf("not about %v, %d values mended", r.NotAbout, p.FixedValues)
	}
}

// TestSkipEmptySchema: the fields that may be missing come last, after all that
// must be there.
func TestSkipEmptySchema(t *testing.T) {
	for _, kw := range []bool{false, true} {
		s, raw := decode(t, TextSchema(tax(t), kw, Form{IDs: TopicIDsTopics, SkipEmpty: true}))
		item := s["properties"].(map[string]any)["items"].(map[string]any)["items"].(map[string]any)
		props, req := item["properties"].(map[string]any), item["required"].([]any)
		if len(props) != len(req)+len(optionalFields) || item["additionalProperties"] != false {
			t.Errorf("%d fields, %d required", len(props), len(req))
		}
		last := 0
		for _, k := range req {
			if slices.Contains(optionalFields, k.(string)) {
				t.Errorf("%s must be answered", k)
			}
			last = max(last, strings.Index(raw, `"`+k.(string)+`":{`))
		}
		for _, k := range optionalFields {
			if at := strings.Index(raw, `"`+k+`":{`); at < last {
				t.Errorf("%s stands before a field that must be answered", k)
			} else {
				last = at
			}
		}
		if slices.Contains(req, any("kw")) != kw {
			t.Errorf("keywords %v: %v", kw, req)
		}
	}
}

// TestParseSkipped: a field left out says what it says when empty, and isn't
// counted as a repair.
func TestParseSkipped(t *testing.T) {
	answer := func(rest string) string {
		return `{"items":[{"i":0,"lng":"ar-iq","sent":"negative","score":-60,"conf":80,"ents":[],"topics":["services.electricity"],"intent":"complaint"` + rest + `}]}`
	}
	full, _, _, err := ParseText(answer(`,"new_topics":[],"emotion":"none","tox":"none","flags":[],"ppl":0`), []int{0}, tax(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	short, missing, probs, err := ParseText(answer(""), []int{0}, tax(t), nil)
	if err != nil || len(missing) > 0 {
		t.Fatalf("missing %v: %v", missing, err)
	}
	a, b := full[0], short[0]
	if a.Emotion != b.Emotion || b.Emotion != "none" || a.Toxicity != b.Toxicity || b.Toxicity != "none" || len(b.NewTopics) > 0 || b.Spam || b.PrivatePersonMentions != 0 {
		t.Errorf("read as %+v, want %+v", b, a)
	}
	if !reflect.DeepEqual(probs, Problems{}) {
		t.Errorf("counted as repairs: %+v", probs)
	}
}

func TestTextThreads(t *testing.T) {
	a := Thread{Context{Page: "A", Post: "أ"}, []ItemInput{{I: 0, Kind: "comment", Text: "حلو", ReplyTo: -1}}}
	b := Thread{Context{Page: "B", Post: "ب"}, []ItemInput{{I: 1, Kind: "comment", Text: "لا", ReplyTo: -1}}}
	if got := TextThreads([]Thread{a}); got != TextUser(a.Context, a.Items) {
		t.Errorf("one thread is rendered otherwise than before:\n%s", got)
	}
	got := TextThreads([]Thread{a, b})
	parts := strings.Split(got, "<thread>")
	if len(parts) != 3 || !strings.Contains(parts[1], "post: أ") || !strings.Contains(parts[1], "حلو") || strings.Contains(parts[1], "لا") ||
		!strings.Contains(parts[2], "post: ب") || !strings.Contains(parts[2], `"i":1`) {
		t.Errorf("each thread must hold its own context and items:\n%s", got)
	}
}
