package prompt

import (
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// Shown is what one picture or video of a post shows, as its own reading found
// it. Most posts say the main thing there, not in their text (the owner, 2
// January 2027), so the text routes can be told (Form.CommentMedia,
// Form.PostMedia).
type Shown struct {
	// Kind: image, video, or cover (a video's cover picture, when the video
	// itself wasn't read).
	Kind string `json:"kind"`
	// Desc is one English sentence, OCR the writing in it, Speech what is said.
	Desc   string `json:"desc,omitempty"`
	OCR    string `json:"ocr,omitempty"`
	Speech string `json:"speech,omitempty"`
}

// Kinds of Shown.
const (
	ShownImage = "image"
	ShownVideo = "video"
	ShownCover = "cover"
)

// shownLeast is the shortest piece worth keeping of a text that doesn't fit.
const shownLeast = 30

// Letters is how long the texts of a post's pictures and videos are together.
func Letters(shows []Shown) int {
	n := 0
	for _, s := range shows {
		n += utf8.RuneCountInString(s.Desc) + utf8.RuneCountInString(s.OCR) + utf8.RuneCountInString(s.Speech)
	}
	return n
}

// CapShown keeps about limit letters of a post's pictures and videos, in
// their order: the descriptions first, in up to half of it, then the writing,
// then the speech, which so is cut first. A picture that nothing is left of is
// left out.
func CapShown(shows []Shown, limit int) []Shown {
	left := limit
	out := make([]Shown, len(shows))
	// fit is as much of s as may still go in, at most so many letters.
	fit := func(s string, most int) string {
		most = min(most, left)
		n := utf8.RuneCountInString(s)
		if n > most {
			if most < shownLeast {
				return ""
			}
			s = textnorm.Truncate(s, most-2)
			n = utf8.RuneCountInString(s)
		}
		left -= n
		return s
	}
	for i, s := range shows {
		out[i].Kind = s.Kind
		if room := left - limit/2; i == 0 || utf8.RuneCountInString(s.Desc) <= room {
			out[i].Desc = fit(s.Desc, room)
		}
	}
	for i, s := range shows {
		out[i].OCR = fit(s.OCR, left)
	}
	for i, s := range shows {
		out[i].Speech = fit(s.Speech, left)
	}
	for i, s := range shows {
		if out[i].Desc == "" && utf8.RuneCountInString(s.Desc) <= left {
			out[i].Desc = fit(s.Desc, left)
		}
	}
	return slices.DeleteFunc(out, func(s Shown) bool { return s == Shown{Kind: s.Kind} })
}

// ShownText is all that is shown and said, for finding names in it.
func ShownText(shows []Shown) string {
	var all []string
	for _, s := range shows {
		all = append(all, s.Desc, s.OCR, s.Speech)
	}
	return strings.Join(all, "\n")
}

// What the instructions say about pictures and videos: first what they are,
// then for the comments and for the posts.
const (
	shownHead = `
PICTURES AND VIDEOS
- Most posts say the main thing in their picture or video, not in their text. What a program found in each of them is listed in order: kind (image, video, or cover: the cover picture of a video), desc (what is seen, in English), ocr (the writing in it), speech (what is said in it, written down by a program: expect mistakes). What was too long ends in "…".
`
	shownComments = `- post_shows in the context belongs to the post that the comments answer. A comment can answer the picture, the writing in it or what is said, and not the post's text: "كذاب" under a speech is about the one who speaks, "شكد سعره" under a picture is about the product shown. Read every comment in the light of all of it. Still list only what the comment itself is about, not everything the post shows.
`
	shownPosts = `- shows on a post is part of it: read its text and what is shown and said together, as one message. Sentiment, topics, intent, flags and kw are those of the whole post, not of its text alone. lng is the language of its text, or, when the text has no words of its own, of what is said or written in the picture.
`
	shownNames = `- Entities of a post with shows: first list every one that its text names, exactly as you would without the pictures; then add those that are only seen, written or said there and that the post is about. One that is only shown never takes the place of one that the text names. hints are the registry entities found in its text, shows_hints those found only in what is shown; copy the id of either exactly.
`
	// In place of shownNames with Form.Named.
	shownNamed = `- named: exactly one line for every entry of a post's hints that isn't marked ambiguous, in their order, none left out; [] when it has none. They are names found in its text. id: copied exactly. about: true when the post tells something about it, or it acts, speaks, is responsible, is praised, blamed, advertised or thanked, or is where or at which the thing told happens, however briefly; false only when the name merely stands there, as in a list of hashtags, a signature or a set phrase, or when the word means something else here. That the picture shows something else is no reason for false. sent, score and aspect: toward it, as for ents; neutral, 0 and other when about is false.
- ents of a post: everything that isn't in named already. First the other entities that its text names, exactly as you would without the pictures; then those that are only seen, written or said there and that the post is about. shows_hints are the registry entities found only in what is shown; copy the id of a hint exactly.
`
)

// shownChange puts them before the first section.
func (f Form) shownChange() [2]string {
	s := shownHead
	if f.CommentMedia {
		s += shownComments
	}
	if f.PostMedia {
		s += shownPosts
		if f.Named {
			s += shownNamed
		} else {
			s += shownNames
		}
	}
	return [2]string{"\nLANGUAGE\n", s + "\nLANGUAGE\n"}
}
