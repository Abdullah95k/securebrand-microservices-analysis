// Package discover is the keyword list that grows (REQ-027, the owner's
// D-094): once a day it counts the hashtags and short phrases in items
// matched to a keyword group, and turns the terms that keep coming back or
// are rising into candidates, with entities approved in the last week. A
// model checks each candidate later; the owner's list and its variants
// never change here, and discovered terms never count as a match
// themselves. Counts only: no item text is stored, and neither the owner's
// keywords nor the terms are logged.
package discover

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// Kinds of counted terms.
const (
	KindHashtag = "hashtag"
	KindPhrase  = "phrase"
	KindEntity  = "entity"
)

// maxTermsPerItem bounds the terms one long post adds.
const maxTermsPerItem = 300

var (
	hashtagRe = regexp.MustCompile(`#[\p{L}\p{M}\p{N}_]+`)
	handleRe  = regexp.MustCompile(`@[\p{L}\p{M}\p{N}_.]+`)
	// breakRe: punctuation and line ends; a phrase never spans one.
	breakRe = regexp.MustCompile(`[\n\r.!?؟،,;:؛()\[\]{}"“”«»…|/\\*]+`)
)

// kurdishStop holds Kurdish function words, Sorani (Arabic script) and
// Kurmanji (Latin), normalised; the Arabic and English ones are
// textnorm's.
var kurdishStop = func() map[string]bool {
	words := `
و لە لە بۆ کە ئەم ئەو بە لەگەڵ دە یان هەر نە زۆر من تۆ ئێمە ئەوان هەموو چی کێ لەسەر تا بێ وەک ئێستا پێ
بوو دەکات کرد هەیە نییە ئەوە ئەمە لێ بەڵام چونکە ئەگەر دوای پێش ناو سەر خۆ خۆی ئەوەی ئەمەی بەم بەو
u û ji di de da bi ku ev ew li ser bo jî ne na yan an heta pir min te wî wê em hûn ewan her çi kî çawa ka jê
re ra bû ye in e jibo vê wan me
`
	m := map[string]bool{}
	for _, w := range strings.Fields(words) {
		m[textnorm.Normalize(w)] = true
	}
	return m
}()

func stop(norm string) bool { return textnorm.IsStopword(norm) || kurdishStop[norm] }

// Term is one term of an item: its kind, its key (normalised: the term
// counted and compared) and a form as written (for the people and the
// model who read it).
type Term struct {
	Kind, Key, Spelling string
}

// HashtagKey is a hashtag's key: "#" and the normalised tag, its words
// joined by "_" ("" when nothing is left).
func HashtagKey(tag string) string {
	norm := strings.ReplaceAll(textnorm.Normalize(strings.TrimLeft(tag, "#")), " ", "_")
	if !hasLetter(norm) || utf8.RuneCountInString(norm) < 2 {
		return ""
	}
	return "#" + norm
}

// PhraseKey is a phrase's key: its normalised words.
func PhraseKey(s string) string { return textnorm.Normalize(s) }

// Extract returns an item's distinct terms: its hashtags (from the record
// and the text), and its phrases of 1 to maxWords words that hold no stop
// word, with tagged accounts (remove), links, @handles, e-mail addresses,
// phone numbers and numbers left out. A one-word phrase has at least three
// letters.
func Extract(text string, hashtags []string, remove []textnorm.Span, maxWords int) []Term {
	if maxWords < 1 {
		maxWords = 1
	}
	text = textnorm.MaskSpans(text, remove, " | ", nil)
	var out []Term
	seen := map[string]bool{}
	add := func(t Term) bool {
		if t.Key == "" || seen[t.Key] {
			return len(out) < maxTermsPerItem
		}
		seen[t.Key] = true
		out = append(out, t)
		return len(out) < maxTermsPerItem
	}
	for _, tag := range append(append([]string(nil), hashtags...), hashtagRe.FindAllString(text, -1)...) {
		tag = strings.TrimLeft(strings.TrimSpace(tag), "#")
		if !add(Term{Kind: KindHashtag, Key: HashtagKey(tag), Spelling: "#" + textnorm.Display(tag)}) {
			return out
		}
	}
	text = hashtagRe.ReplaceAllString(text, " | ")
	text = handleRe.ReplaceAllString(textnorm.StripLinks(text), " | ")
	text = strings.NewReplacer("[email]", " | ", "[phone]", " | ").Replace(textnorm.MaskPII(text))
	for _, seg := range breakRe.Split(text, -1) {
		words := strings.FieldsFunc(seg, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.Is(unicode.Mn, r) && r != 'ـ'
		})
		var keys, shown []string
		flush := func() bool {
			for i := range keys {
				for n := 1; n <= maxWords && i+n <= len(keys); n++ {
					if n == 1 && utf8.RuneCountInString(keys[i]) < 3 {
						continue
					}
					t := Term{Kind: KindPhrase, Key: strings.Join(keys[i:i+n], " "), Spelling: strings.Join(shown[i:i+n], " ")}
					if !add(t) {
						return false
					}
				}
			}
			keys, shown = keys[:0], shown[:0]
			return true
		}
		for _, w := range words {
			norm := textnorm.Normalize(w)
			if norm == "" || strings.Contains(norm, " ") || !hasLetter(norm) || utf8.RuneCountInString(norm) < 2 || stop(norm) {
				if !flush() {
					return out
				}
				continue
			}
			keys = append(keys, norm)
			shown = append(shown, textnorm.Display(w))
		}
		if !flush() {
			return out
		}
	}
	return out
}

func hasLetter(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}
