package prompt

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
)

// What a post as a whole is about, its text together with its pictures and
// videos, asked on its own: without the names, which the reading of its text
// gives. One reading asked for both left out names of the text, three times out
// of three (2 January 2027). On trial only: Form.Whole asks about it in a second
// request, MediaParts.Whole along with the post's picture.

// WholeFields are the answers about it, in the schema's order.
var WholeFields = []string{"sent", "score", "conf", "topics", "intent", "emotion", "flags"}

// wholeFlags: code switching is the text's.
var wholeFlags = slices.DeleteFunc(slices.Clone(Flags), func(f string) bool { return f == "cs" })

const (
	wholeStart = `You analyse posts of Iraqi social media for brand and media monitoring. Each request holds a list of posts (items), each with its text and with what a program found in its pictures and videos. The names in them are read elsewhere: say only what each post as a whole is about. Return exactly one result per item, with the same "i".
`
	wholeShown = `- shows on a post is part of it: read its text and what is shown and said together, as one message. Every answer is about the whole post, not about its text alone. When its text says little by itself, what is shown and said is what the post is about.

LANGUAGE
- Content is mostly Iraqi Arabic dialect and Modern Standard Arabic (news), also Arabizi (Arabic written in Latin letters and digits), English, Kurdish and mixtures.
`
	wholeEnd = `
OUTPUT
Answer only with the JSON object the schema requires. Never translate, quote or explain the items.

`
	wholeMedia = `- post: the whole post that the image belongs to: its text (post) and the image read together, as one message. Everything above is about the image alone; post is about the whole, not about the text alone nor about the image alone. Without a text it is what the image says. The rules for its answers, where "the item" is the post:
`
)

// wholeRules are the text routes' own rules for these answers, without what
// isn't asked: a second wording would be a second meaning.
func wholeRules() string {
	s := section("SENTIMENT") + "\n" + section("TOPICS AND SIGNALS")
	s = change(s, [2]string{` and nothing is proposed. kw (only when the schema asks for it): up to 5 short keywords in the item's language.`, `.`})
	for _, start := range []string{"- new_topics: ", "- tox: ", "  - cs: "} {
		s = withoutLine(s, start)
	}
	return s
}

// section is a part of textInstructions, its heading and its lines.
func section(name string) string {
	_, s, _ := strings.Cut(textInstructions, "\n"+name+"\n")
	s, _, _ = strings.Cut(s, "\n\n")
	return name + "\n" + s + "\n"
}

// withoutLine takes the line out that begins so.
func withoutLine(s, start string) string {
	before, rest, ok := strings.Cut(s, "\n"+start)
	if !ok {
		return s
	}
	_, after, _ := strings.Cut(rest, "\n")
	return before + "\n" + after
}

// wholeSystem are the instructions of a request with Form.Whole.
func wholeSystem(tax *taxonomy.Taxonomy, f Form) string {
	_, head, _ := strings.Cut(textInstructions, "\nTAXONOMY")
	return topicList(wholeStart+shownHead+wholeShown+"\n"+wholeRules()+wholeEnd+"TAXONOMY"+head, tax, f.ShortNames)
}

// wholeProps are the schema's entries of WholeFields; topic is how a topic is
// given.
func wholeProps(topic map[string]any) map[string]any {
	return map[string]any{
		"sent":    enum(Sentiments),
		"score":   integer(),
		"conf":    integer(),
		"topics":  array(topic),
		"intent":  enum(Intents),
		"emotion": enum(Emotions),
		"flags":   array(enum(wholeFlags)),
	}
}

// ParseWhole reads what the answer about a picture says of its whole post
// (MediaParts.Whole). Names, language and keywords aren't in it.
func ParseWhole(raw string, tax *taxonomy.Taxonomy) (core.Result, Problems, error) {
	var p Problems
	js, err := ExtractJSON(raw)
	if err != nil {
		return core.Result{}, p, err
	}
	var o struct {
		Post *itemOut `json:"post"`
	}
	if err := json.Unmarshal([]byte(js), &o); err != nil {
		return core.Result{}, p, fmt.Errorf("%w: %w", ErrInvalidJSON, err)
	}
	if o.Post == nil || !oneOf(o.Post.Sent, Sentiments) {
		return core.Result{}, p, ErrInvalidJSON
	}
	o.Post.Lng, o.Post.Ents, o.Post.Named = "none", nil, nil
	return toResult(*o.Post, tax, nil, &p), p, nil
}
