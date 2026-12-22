// Package dialect labels a text's language, and an Arabic text's dialect,
// locally and with no AI spend (owner D-101, L2; docs/master/location-plan.md
// section 4). Languages come from the script and its letters; Arabic
// dialects from a character n-gram classifier trained on the texts the AI
// already labelled. Its accuracy is measured against the AI's labels, not
// against people.
package dialect

import (
	"regexp"
	"strings"
	"unicode"
)

// The Arabic dialects, as AudienceMix and the AI's labels name them.
const (
	Iraqi       = "iraqi"
	Gulf        = "gulf"
	Levantine   = "levantine"
	Egyptian    = "egyptian"
	MSA         = "msa"
	OtherArabic = "other_arabic"
)

// Dialects lists the classes a model may have, in this order.
var Dialects = []string{Iraqi, Gulf, Levantine, Egyptian, MSA, OtherArabic}

// Languages the rules give: Arabic (Arabic script, or Arabizi), Sorani
// Kurdish, Kurmanji Kurdish, Persian, Turkish, English, or another one.
const (
	Arabic   = "ar"
	Sorani   = "ckb"
	Kurmanji = "kmr"
	Persian  = "fa"
	Turkish  = "tr"
	English  = "en"
	Other    = "other"
)

// Label is a text's language and, for Arabic in Arabic script, its
// dialect when the model is sure enough. Lang "" means no words to tell
// (emoji, digits, a link).
type Label struct {
	Lang       string
	Dialect    string  // "" when not Arabic, Arabizi, no model, or not sure enough
	Confidence float64 // the dialect's probability, when a model ran
	Arabizi    bool    // Arabic written in Latin letters and digits
}

// Value is the label as AudienceMix counts it: the dialect, else the
// language ("ar" for Arabic whose dialect isn't known), else "".
func (l Label) Value() string {
	if l.Dialect != "" {
		return l.Dialect
	}
	return l.Lang
}

// Detector labels texts. With no model, Arabic gets no dialect.
type Detector struct {
	Model         *Model
	MinConfidence float64
}

// Detect labels one text.
func (d *Detector) Detect(text string) Label {
	lang, arabizi := Language(text)
	l := Label{Lang: lang, Arabizi: arabizi}
	if lang != Arabic || arabizi || d == nil || d.Model == nil {
		return l
	}
	class, p, ok := d.Model.Predict(text)
	if ok {
		l.Confidence = p
		if p >= d.MinConfidence {
			l.Dialect = class
		}
	}
	return l
}

// Letters is how many letters a text has besides its links, mentions and
// hashtags: how much there is to tell its language from.
func Letters(text string) int {
	n := 0
	for _, r := range clean(text) {
		if unicode.IsLetter(r) {
			n++
		}
	}
	return n
}

var (
	linkRe    = regexp.MustCompile(`(?i)(https?://|www\.)\S+`)
	mentionRe = regexp.MustCompile(`[@#][\p{L}\p{N}_.]+`)
)

// clean drops links, mentions, hashtags and masked contact details, which
// say nothing of the language.
func clean(text string) string {
	text = linkRe.ReplaceAllString(text, " ")
	text = mentionRe.ReplaceAllString(text, " ")
	return strings.NewReplacer("[phone]", " ", "[email]", " ").Replace(text)
}

// Sorani's own letters: reh with a v, lam with a v, oe, yeh with a v, ae.
// Arabic doesn't use them.
func soraniLetter(r rune) bool {
	switch r {
	case 'ڕ', 'ڵ', 'ۆ', 'ێ', 'ە':
		return true
	}
	return false
}

// Persian writes keheh and Farsi yeh where Arabic writes kaf and yeh, and
// has no taa marbuta or alef maqsura.
func persianLetter(r rune) bool { return r == 'ک' || r == 'ی' }
func arabicOnlyLetter(r rune) bool {
	switch r {
	case 'ك', 'ي', 'ة', 'ى':
		return true
	}
	return false
}

var persianWords = set("است", "این", "را", "می", "های", "برای", "خیلی", "هست", "نیست", "شما", "چرا", "ولی", "کنم", "کنید", "میکنم")

var (
	arabiziWords  = set("shlon", "shlonak", "shlonich", "shaku", "maku", "wallah", "walla", "wallahi", "habibi", "habibti", "inshallah", "insha", "yalla", "yallah", "akhi", "ukhti", "mashallah", "khosh", "hwaya", "kulish", "kolish", "3ad", "ya3ni")
	englishWords  = set("the", "and", "is", "are", "you", "to", "of", "for", "in", "it", "this", "that", "with", "my", "your", "not", "be", "have", "was", "so", "but", "what", "good", "thanks", "thank", "love", "nice", "please", "very", "we", "they", "all")
	turkishWords  = set("ve", "bir", "bu", "için", "çok", "ile", "ben", "sen", "değil", "var", "yok", "güzel", "teşekkür", "teşekkürler", "ama", "gibi", "daha", "nasıl", "neden", "şey")
	kurmanjiWords = set("û", "hûn", "wî", "wê", "jî", "çi", "heval", "hevalno", "spas", "bijî", "gelek", "baş", "rojbaş")
	// Short words other languages have too ("24 min", "tu", "di"): one
	// alone says nothing.
	kurmanjiShort = set("ji", "ku", "di", "bi", "ez", "tu", "em", "wan", "min", "te", "ye")
)

func set(ws ...string) map[string]bool {
	m := make(map[string]bool, len(ws))
	for _, w := range ws {
		m[w] = true
	}
	return m
}

// Language tells a text's language from its script, letters and common
// words: "" when it has fewer than two letters.
func Language(text string) (lang string, arabizi bool) {
	text = clean(text)
	var arabic, latin, sorani, persian, arabicOnly int
	for _, r := range text {
		switch {
		case unicode.Is(unicode.Arabic, r) && unicode.IsLetter(r):
			arabic++
			switch {
			case soraniLetter(r):
				sorani++
			case persianLetter(r):
				persian++
			case arabicOnlyLetter(r):
				arabicOnly++
			}
		case unicode.Is(unicode.Latin, r) && unicode.IsLetter(r):
			latin++
		}
	}
	if arabic+latin < 2 {
		return "", false
	}
	if arabic >= latin {
		switch {
		case sorani >= 2 || sorani == 1 && arabic <= 15:
			return Sorani, false
		case persian >= 2 && arabicOnly == 0 || countWords(text, persianWords) >= 2:
			return Persian, false
		}
		return Arabic, false
	}
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	var digitWords, az, en, tr, kmr int
	for _, w := range words {
		if isArabiziWord(w) {
			digitWords++
		}
		if arabiziWords[w] {
			az++
		}
		if englishWords[w] {
			en++
		}
		if turkishWords[w] {
			tr += 2
		}
		if kurmanjiWords[w] {
			kmr += 2
		}
		if kurmanjiShort[w] {
			kmr++
		}
		for _, r := range w {
			switch r {
			case 'ğ', 'ı', 'ö', 'ü':
				tr++
			case 'ê', 'î', 'û':
				kmr++
			}
		}
	}
	if az+digitWords >= 2 || (az+digitWords == 1 && len(words) <= 3) {
		return Arabic, true
	}
	if kmr < 2 {
		kmr = 0
	}
	best, score := Other, 0
	for _, c := range []struct {
		lang string
		n    int
	}{{English, en}, {Turkish, tr}, {Kurmanji, kmr}} {
		if c.n > score {
			best, score = c.lang, c.n
		}
	}
	return best, false
}

// isArabiziWord reports a word of Latin letters with a digit standing for
// an Arabic letter (2 hamza, 3 ain, 5 khaa, 7 haa, 6 taa, 8 ghain, 9 qaf):
// "3ala", "7elo".
func isArabiziWord(w string) bool {
	letters, digits := 0, 0
	for _, r := range w {
		switch {
		case r == '2' || r == '3' || r == '5' || r == '6' || r == '7' || r == '8' || r == '9':
			digits++
		case r >= 'a' && r <= 'z':
			letters++
		case unicode.IsDigit(r):
			return false
		}
	}
	return digits > 0 && letters >= 2
}

func countWords(text string, words map[string]bool) int {
	n := 0
	for _, w := range strings.FieldsFunc(text, func(r rune) bool { return !unicode.IsLetter(r) }) {
		if words[w] {
			n++
		}
	}
	return n
}

// codes number the label values as analysis.language_values does
// (migration 00041), by position: a number is never changed or reused, so
// a new value goes at the end. 0 is a text with no words to tell.
var codes = []string{"", Iraqi, Gulf, Levantine, Egyptian, MSA, OtherArabic, Arabic, Sorani, Kurmanji, Persian, Turkish, English, Other}

// Code gives a label value's number (Other for a value it doesn't know).
func Code(value string) int16 {
	for i, v := range codes {
		if v == value {
			return int16(i) // #nosec G115 -- a short list
		}
	}
	return Code(Other)
}

// Values lists the label values by number.
func Values() []string { return append([]string(nil), codes...) }

// ValueName gives a label number's value as metrics name it: "none" for a
// text with no words, "other" for a number it doesn't know.
func ValueName(code int16) string {
	switch {
	case code == 0:
		return "none"
	case code > 0 && int(code) < len(codes):
		return codes[code]
	}
	return Other
}
