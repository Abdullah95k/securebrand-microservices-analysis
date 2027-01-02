package prompt

import (
	"reflect"
	"strings"
	"testing"
)

func TestCapShown(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("كلام طويل ", 200))
	for name, c := range map[string]struct {
		in    []Shown
		limit int
		check func([]Shown) bool
	}{
		"all of it fits": {[]Shown{{"image", "A bridge.", "افتتاح", ""}, {"video", "A man.", "", "اهلا"}}, 200, func(out []Shown) bool {
			return reflect.DeepEqual(out, []Shown{{"image", "A bridge.", "افتتاح", ""}, {"video", "A man.", "", "اهلا"}})
		}},
		"the speech is cut first": {[]Shown{{"video", "A man.", strings.Repeat("نص ", 30), long}}, 300, func(out []Shown) bool {
			return out[0].Desc == "A man." && out[0].OCR == strings.Repeat("نص ", 30) && strings.HasSuffix(out[0].Speech, "…") && len([]rune(out[0].Speech)) > 150
		}},
		"then the writing": {[]Shown{{"video", "A man.", long, long}}, 300, func(out []Shown) bool {
			return out[0].Desc == "A man." && strings.HasSuffix(out[0].OCR, "…") && out[0].Speech == ""
		}},
		"many descriptions leave room for the writing": {[]Shown{{"image", strings.Repeat("a ", 60), "", ""}, {"image", strings.Repeat("b ", 60), "", ""},
			{"image", strings.Repeat("c ", 60), "السعر", ""}}, 300, func(out []Shown) bool {
			return len(out) == 3 && out[0].Desc != "" && out[2].OCR == "السعر" && out[1].Desc != ""
		}},
		"nothing left of one": {[]Shown{{"image", strings.Repeat("a ", 140), "", ""}, {"image", strings.Repeat("b ", 140), "", ""}}, 300, func(out []Shown) bool {
			return len(out) == 1 && strings.HasPrefix(out[0].Desc, "a")
		}},
		"nothing":      {nil, 300, func(out []Shown) bool { return len(out) == 0 }},
		"an empty one": {[]Shown{{"image", "", "", ""}}, 300, func(out []Shown) bool { return len(out) == 0 }},
	} {
		out := CapShown(c.in, c.limit)
		if !c.check(out) || Letters(out) > c.limit {
			t.Errorf("%s: %d letters: %+v", name, Letters(out), out)
		}
	}
}

// What a post shows stands in the context of its comments, or beside the text
// of the post; without any, a request is what it was.
func TestTextUserShows(t *testing.T) {
	shows := []Shown{{Kind: ShownVideo, Desc: "A man speaks.", Speech: "اهلا"}}
	want := `"shows":[{"kind":"video","desc":"A man speaks.","speech":"اهلا"}]`
	if got := TextUser(Context{}, []ItemInput{{Kind: "post", Text: "x", ReplyTo: -1, Shows: shows}}); !strings.Contains(got, want) {
		t.Errorf("a post: %s", got)
	}
	// Names of its text and names that only its pictures show stand apart.
	want = `"hints":[{"id":"a","name":"A"}],"shows_hints":[{"id":"b","name":"B"}]`
	if got := TextUser(Context{}, []ItemInput{{Kind: "post", Text: "x", ReplyTo: -1, Shows: shows, Hints: []Hint{{ID: "a", Name: "A"}}, ShowsHints: []Hint{{ID: "b", Name: "B"}}}}); !strings.Contains(got, want) {
		t.Errorf("a post's hints: %s", got)
	}
	got := TextUser(Context{Page: "P", Post: "x", Shows: shows}, []ItemInput{{Kind: "comment", Text: "y", ReplyTo: -1}})
	if !strings.Contains(got, "post: x\npost_shows: [{\"kind\":\"video\"") || strings.Contains(got, `"shows"`) {
		t.Errorf("a comment: %s", got)
	}
	if got := TextUser(Context{Page: "P", Post: "x"}, []ItemInput{{Kind: "comment", Text: "y", ReplyTo: -1}}); strings.Contains(got, "shows") {
		t.Errorf("without: %s", got)
	}
}
