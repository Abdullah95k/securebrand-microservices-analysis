package prompt

import (
	"regexp"
	"strings"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// The request that only perceives a file (the owner's D-234): what is written,
// shown and said in it, not what it means. Its post is judged once, with what
// was perceived in all its files. So it has no topic list and asks for no mood,
// topics, advertising, or breaches that need no eyes. Only the names it finds can
// keep the mood toward each (MediaParts.NameMoods), for those who read that
// until the post's reading gives it.

// perceived marks the versions of such a request, nameMoods those that also ask
// for the mood toward each name.
const perceived, nameMoods = "+see", "+moods"

// Perceived reports whether a result with this prompt version is what was
// perceived only.
func Perceived(promptVersion string) bool {
	return strings.Contains(promptVersion+"+", perceived+"+")
}

// namesJudged is whether such a result has the mood toward each name.
func namesJudged(promptVersion string) bool {
	return !Perceived(promptVersion) || strings.Contains(promptVersion+"+", nameMoods+"+")
}

const (
	// A perceived file's writing and description can be longer: they are all
	// that its post's reading learns of it.
	maxSeenOCRRunes, maxSeenDescRunes = 1500, 800
	// maxAltRunes is how much of the platform's own description goes along.
	maxAltRunes = 1000
	// PerceiveTokens is the least room an answer needs with that much writing.
	PerceiveTokens = 4000
)

// VisualFlags are the breaches that only whoever sees the file can find.
var VisualFlags = []string{"child_safety", "sexual_content", "graphic_violence", "weapons"}

const perceiveInstructions = `You look at images (or the key frames of a video, in order, with its speech transcript) published on Iraqi social media, and say what is in them, for brand and media monitoring. Whoever reads your answer doesn't see the image: together with the post's text it is all they have to understand the post. Report what is there. Don't judge it, and don't say what you think of the post.

The page that published it, the post's text and alt, when given, are context. alt is another machine's description of the same image: it can help with small writing, but it can be wrong, and the image decides. Never take a person's name from it.

- logos: brands visible as logos, signs or product packaging; name, id (copy a hint's id when it matches, else ""), conf (0 to 100).
- ocr: text visible in the image, verbatim in its original language, at most 1500 characters ("" if none). Headlines and main text first, small print last; numbers, prices and dates exactly as written; what stands in several frames of a video only once.
- desc: what is shown, in English. One sentence when that is enough, else two or three: who does what (people by their role, or by a name that is written or spoken), where, and what in it carries a mood, such as mockery, mourning, celebration, anger or fear. For a designed card, a poster, or a screenshot of a post, a chat or an article, say what it is and whose, and what it is about. For a video, what happens in it, and the main points of what is said.
- labels: up to 8 English nouns for objects and scene.
- people: how many people are visible. Never identify anyone from their face; name a person only if the name is written in the image or spoken in the transcript.
- ents: brands, organisations, public persons, positions, places and events shown, written or spoken (never private persons): name, type, id (copy a hint's id when it is that one, else ""). A position is an office, whoever holds it: "وزير الكهرباء" is "Minister of Electricity of Iraq". A hint marked ambiguous matched only a generic name: use its id only when the image or the transcript clearly means that one.
- flags, usually []: what the image itself shows and a person has to review: child_safety (sexualisation, abuse or exploitation of minors), sexual_content (explicit sexual content or nudity), graphic_violence (gore, or celebrating injury or killing), weapons (selling or buying weapons or ammunition). News images reporting such things are not breaches.
`

// perceiveMoods asks for the mood toward each name (MediaParts.NameMoods).
const perceiveMoods = `- sent, score, aspect, in ents: how the image, its text or the transcript speaks of that name: sent (positive, negative, neutral, mixed), score (a whole number from -100 to 100) and the aspect it is about. neutral, 0 and general for a name that is only shown or mentioned.
`

const perceiveEnd = `
Answer only with the JSON object the schema requires.
`

// seenEntitySchema is a name without what is thought of it.
func seenEntitySchema() map[string]any {
	return object(map[string]any{"name": str(), "type": enum(EntityTypes), "id": str()}, []string{"name", "type", "id"})
}

// CoverSeen is CoverToo for a request that only perceives.
const CoverSeen = "The last image isn't a frame: it is the post's cover, the picture people see before the video plays. Its text, logos and names count like the video's own."

// Cover says, in a request with these parts, which picture the cover is.
func (p MediaParts) Cover() string {
	if p.Perceive {
		return CoverSeen
	}
	return CoverToo
}

// MediaFrom adds to what an image is (MediaAbout) the page it is on, which
// didn't publish it itself when it is in a comment, and the platform's own
// description of it (AltText), for a request that only perceives.
func MediaFrom(about, page string, comment bool, alt string) string {
	lines := []string{about}
	if page = strings.Join(strings.Fields(page), " "); page != "" && comment {
		page += " (the image is in a comment there, not from the page itself)"
	}
	if page != "" {
		lines = append(lines, "page: "+page)
	}
	if alt != "" {
		lines = append(lines, "alt: "+alt)
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

var (
	// altStart is where a platform's automatic description begins. Before it
	// can stand who published it, and who is tagged.
	altStart = regexp.MustCompile(`(?i)\b(?:may be|image may contain)\b|قد تكون|ربما تكون`)
	altBy    = regexp.MustCompile(`(?i)^\s*(?:photo|photos|image|video|reel|post)?\s*(?:shared\s+|posted\s+)?by\b|(?i)^\s*(?:photo|image|video|reel) (?:shared|tagging)\b|^\s*(?:صورة|فيديو|ريلز|منشور)\s+(?:بواسطة|من|شاركها|شاركه|تمت مشاركتها)`)
	altNone  = regexp.MustCompile(`(?i)^\s*(?:no (?:photo|image|video) description available|لا يتوفر (?:أي )?وصف)`)
	altWho   = regexp.MustCompile(`[@＠][\p{L}\p{N}_][\p{L}\p{N}_.]*`)
)

// AltText is what of a platform's own description of a picture goes along with
// it: the description itself, without who published it or is tagged in it, and
// without handles; "" when nothing is left.
func AltText(s string) string {
	if altNone.MatchString(s) {
		return ""
	}
	if at := altStart.FindStringIndex(s); at != nil {
		s = s[at[0]:]
	} else if altBy.MatchString(s) {
		return ""
	}
	s = strings.Join(strings.Fields(altWho.ReplaceAllString(s, "")), " ")
	return textnorm.Truncate(s, maxAltRunes)
}

// ParsePerceived validates the answer to a request that only perceives, asked
// with this prompt version: as ParseMedia, without a mood, topics and
// advertising. The names have one only when it was asked for.
func ParsePerceived(raw, promptVersion string, reg *entities.Registry) (core.MediaResult, Problems, error) {
	return parseMedia(raw, nil, reg, true, namesJudged(promptVersion))
}
