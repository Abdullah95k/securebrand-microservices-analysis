package prompt

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	contracts "github.com/abdullah95k/securebrand-contracts"
)

// KeywordsPromptVersion is recorded with every keyword's variants, and is
// part of the input hash: bump it on any change to the keywords prompt or
// schema, and every listed keyword runs again.
const KeywordsPromptVersion = "kw1"

// KeywordsSystem instructs the model that finds a keyword's variants.
const KeywordsSystem = `You help a service that monitors Iraqi social media (Facebook, Instagram, TikTok, YouTube, X) for brands and media analysts. Collectors search and match a list of keywords; a post that writes a keyword another way is missed. For every keyword given, list the other spellings people in Iraq really type to mean the same person, place, brand or thing:

- dialect: Iraqi Arabic forms and colloquial words for it.
- arabizi: Arabic in Latin letters and digits (2 for hamza, 3 for ain, 5 for kha, 6 for ta, 7 for ha, 8 or g for qaf, 9 for sad), as people commonly write it; language ar-Latn.
- nickname: nicknames, short forms, abbreviations and popular names for the same person, place, brand or thing.
- misspelling: typing mistakes people really make (swapped, missing or doubled letters, a near letter on the keyboard).
- kurdish: the Sorani form (language ckb, Arabic script) and the Kurmanji or Badini form (language kmr, Latin script).
- hashtag: hashtags people use for it, with the # and underscores between words (#بغداد, #بغداد_الان).
- other: the usual name in English, and other forms.

Spellings that differ only in hamza forms (أ إ آ ا), ة or ه, ى or ي, ك or ک, diacritics, tatweel, letter case or apostrophes are already matched: don't list them. Don't repeat the keyword itself. Give the language of each spelling: ar (Arabic in Arabic letters), ar-Latn (Arabizi), ckb, kmr or en. Set ambiguous to true when the spelling is also a common word or another well-known name, so a match on it alone would mostly find unrelated posts. confidence (0 to 100) is how sure you are that people really write it this way for this keyword. List the most used first. Fewer is fine: never invent spellings nobody uses.

Answer only with the JSON object the schema requires, one entry per keyword id.`

// The answer's closed lists.
var (
	keywordKinds = []string{"dialect", "arabizi", "nickname", "misspelling", "kurdish", "hashtag", "other"}
	// The contract's variant languages (analysis.v1.KeywordVariant).
	keywordLangs = []string{"ar", "ar-Latn", "ckb", "kmr", "en"}
)

// KeywordInput is one keyword shown to the model. ID is the request's own
// short ID ("k1"), mapped back to the keyword by the caller.
type KeywordInput struct {
	ID       string
	Keyword  string
	Language string
	Group    string
}

// KeywordsUser renders the keywords. A keyword's group is shown when the
// list set it (it isn't contracts.KeywordGroup of the keyword: "baghdad"
// for بغداد): it tells the model what the keyword means. A derived group
// (zain, zain-iraq, or a "k-" hash) says nothing the keyword doesn't.
func KeywordsUser(in []KeywordInput, maxVariants int) string {
	type shown struct {
		ID       string `json:"id"`
		Keyword  string `json:"keyword"`
		Language string `json:"language"`
		Group    string `json:"group,omitempty"`
	}
	list := make([]shown, len(in))
	for i, k := range in {
		list[i] = shown{ID: k.ID, Keyword: k.Keyword, Language: k.Language}
		if k.Group != contracts.KeywordGroup(k.Keyword) {
			list[i].Group = k.Group
		}
	}
	enc, _ := json.Marshal(list)
	return "At most " + strconv.Itoa(maxVariants) + " variants per keyword.\n<keywords>\n" + string(enc) + "\n</keywords>"
}

// KeywordsSchema is the answer schema: {"keywords": [{"id", "variants"}]}.
func KeywordsSchema() map[string]any {
	v := object(map[string]any{
		"spelling":   str(),
		"language":   enum(keywordLangs),
		"kind":       enum(keywordKinds),
		"ambiguous":  map[string]any{"type": "boolean"},
		"confidence": integer(),
	}, []string{"spelling", "language", "kind", "ambiguous", "confidence"})
	k := object(map[string]any{"id": str(), "variants": array(v)}, []string{"id", "variants"})
	return object(map[string]any{"keywords": array(k)}, []string{"keywords"})
}

// KeywordVariant is one validated variant.
type KeywordVariant struct {
	// ID is contracts.KeywordID with the listed keyword's group.
	ID         string
	Spelling   string
	Language   string
	Script     string // arabic or latin, from the spelling itself
	Kind       string
	Confidence float64
	Ambiguous  bool
}

// MaxSpellingRunes bounds a variant's length.
const MaxSpellingRunes = 80

// ParseKeywords validates the answer for the keywords asked. A variant's
// ID is contracts.KeywordID with the keyword's group and the variant's
// language. Empty or overlong spellings, unknown kinds or languages, and
// spellings that fold (contracts.FoldKeyword) to the keyword's or to a more
// confident variant's are dropped; at most maxVariants are kept per
// keyword, the most confident first. A keyword missing from the answer is
// left out of the result (it is tried again later); one answered with no
// variants is present with none.
func ParseKeywords(raw string, in []KeywordInput, maxVariants int) (map[string][]KeywordVariant, error) {
	js, err := ExtractJSON(raw)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Keywords []struct {
			ID       string `json:"id"`
			Variants []struct {
				Spelling   string  `json:"spelling"`
				Language   string  `json:"language"`
				Kind       string  `json:"kind"`
				Ambiguous  bool    `json:"ambiguous"`
				Confidence float64 `json:"confidence"`
			} `json:"variants"`
		} `json:"keywords"`
	}
	if err := json.Unmarshal([]byte(js), &doc); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidJSON, err)
	}
	asked := make(map[string]KeywordInput, len(in))
	for _, k := range in {
		asked[k.ID] = k
	}
	out := map[string][]KeywordVariant{}
	for _, a := range doc.Keywords {
		k, ok := asked[a.ID]
		if !ok {
			continue
		}
		if _, done := out[a.ID]; done {
			continue
		}
		vs := []KeywordVariant{}
		for _, v := range a.Variants {
			sp := strings.Join(strings.Fields(v.Spelling), " ")
			if f := contracts.FoldKeyword(sp); f == "" || f == "#" || utf8.RuneCountInString(sp) > MaxSpellingRunes ||
				!oneOf(v.Kind, keywordKinds) || !oneOf(v.Language, keywordLangs) {
				continue
			}
			// Arabic in Latin letters is Arabizi (ar-Latn), and ar-Latn in
			// Arabic letters is plain ar, whatever the model said.
			lang, script := v.Language, Script(sp)
			switch {
			case lang == "ar" && script == "latin":
				lang = "ar-Latn"
			case lang == "ar-Latn" && script == "arabic":
				lang = "ar"
			}
			var p Problems
			vs = append(vs, KeywordVariant{ID: contracts.KeywordID(k.Group, lang, sp), Spelling: sp, Language: lang,
				Script: script, Kind: v.Kind, Confidence: clamp(percent(v.Confidence), 0, 1, &p), Ambiguous: v.Ambiguous})
		}
		// The most confident first; of spellings folding alike, the most
		// confident stays.
		sort.SliceStable(vs, func(i, j int) bool { return vs[i].Confidence > vs[j].Confidence })
		seen := map[string]bool{contracts.FoldKeyword(k.Keyword): true}
		kept := vs[:0]
		for _, v := range vs {
			if f := contracts.FoldKeyword(v.Spelling); !seen[f] && len(kept) < maxVariants {
				seen[f] = true
				kept = append(kept, v)
			}
		}
		vs = kept
		out[a.ID] = vs
	}
	return out, nil
}

// Script is "arabic" when the spelling has a letter in Arabic script,
// "latin" otherwise.
func Script(s string) string {
	for _, r := range s {
		if unicode.Is(unicode.Arabic, r) && unicode.IsLetter(r) {
			return "arabic"
		}
	}
	return "latin"
}
