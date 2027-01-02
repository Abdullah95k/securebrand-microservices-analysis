package prompt

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/currency"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// MediaParts are the optional questions of an image or video request (the
// owner's D-109). With none, the instructions, the schema and their
// versions are exactly those without them.
type MediaParts struct {
	// Screenshots: a customer's problem with a company or an app.
	Screenshots bool
	// NewsCards: a designed news or quote card.
	NewsCards bool
	// LogoTypes: what each logo stands for (LogoTypes, the list).
	LogoTypes bool
	// Whole: what the whole post is about that the image belongs to (on trial
	// only).
	Whole bool
	// Perceive: only what is written, shown and said in it, not what it means
	// (perceive.go). Not together with Whole.
	Perceive bool
	// NameMoods, with Perceive: the mood toward each name too.
	NameMoods bool
}

// suffix marks the versions of a request with optional questions.
func (p MediaParts) suffix() (s string) {
	if p.Perceive {
		s += perceived
		if p.NameMoods {
			s += nameMoods
		}
	}
	if p.Screenshots {
		s += "+shot"
	}
	if p.NewsCards {
		s += "+card"
	}
	if p.LogoTypes {
		s += "+logo"
	}
	if p.Whole {
		s += "+whole"
	}
	return s
}

// PromptVersion and SchemaVersion are what an image's or video's result is
// recorded with: switching a question on or off is a change of prompt.
func (p MediaParts) PromptVersion() string { return PromptVersion + p.suffix() }

// SchemaVersion is PromptVersion's schema.
func (p MediaParts) SchemaVersion() string { return SchemaVersion + p.suffix() }

// WithCover marks the prompt version of a video read together with its post's
// cover (CoverToo): the same instructions and schema, one picture more.
const WithCover = "+cover"

// CoverToo says, in such a request, which picture the cover is.
const CoverToo = "The last image isn't a frame: it is the post's cover, the picture people see before the video plays. Its text, logos, names and topics count like the video's own."

// SchemaOf is the schema version of a stored image or video result, whose
// prompt version alone is kept.
func SchemaOf(promptVersion string) string {
	promptVersion = strings.TrimSuffix(promptVersion, WithCover)
	if _, parts, ok := strings.Cut(promptVersion, "+"); ok {
		return SchemaVersion + "+" + parts
	}
	return SchemaVersion
}

const shotInstructions = `- shot: [] unless the image is a customer's own photo or screenshot of a problem with a company or an app, or of an internet speed test (not a company's advert); then one entry. kind: speed_test, no_signal (no network or service on a device), app_error (an app's or site's error message), failed_payment (a payment, top-up or transfer that failed), support_chat (a chat with a company's support). name, id: the company or app it is about (id as for logos). down, up: the speeds as written, without the unit, and unit: their unit; ping: in ms; amount, currency (ISO 4217): of a failed payment, as written. error: the error's code or words, verbatim, at most 200 characters. "" for anything you can't read: never guess. conf (0 to 100). Never put a customer's name, phone, card, account or transfer number in shot.
`

const cardInstructions = `- card: [] unless the image is a designed card with a headline or a quote under the name or logo of a news outlet or an official page; then one entry. kind: news or quote. page: that name as written; id as for logos. text: the headline or the quoted words, verbatim, at most 300 characters. speaker: the person quoted, only a public person, else "". date: the date printed on the card as YYYY-MM-DD, only when its day, month and year are all printed, else "". conf (0 to 100). Report only what is on the card, never whether it is real.
`

const logoTypeInstructions = `- type, in logos: what the logo stands for: brand (a company, shop, app or service), product, organization (a ministry or other authority, party, union, club, charity, school), media_outlet (a channel, newspaper, news agency or news page), person_public (a public person's own emblem or name as a sign), other (also when you can't tell).
`

// LogoTypes is what a logo can stand for: the entity types that have one.
var LogoTypes = []string{"brand", "product", "organization", "media_outlet", "person_public", "other"}

// ScreenshotKinds and NewsCardKinds are the kinds the model chooses from.
var (
	ScreenshotKinds = []string{core.ShotSpeedTest, core.ShotNoSignal, core.ShotAppError, core.ShotFailedPayment, core.ShotSupportChat}
	NewsCardKinds   = []string{core.CardNews, core.CardQuote}
	speedUnits      = []string{"kbps", "mbps", "gbps", "none"}
)

// Both are lists of at most one entry: [] is the shortest way to say "not
// one", which most images aren't.
func shotSchema() map[string]any {
	return array(object(map[string]any{
		"kind": enum(ScreenshotKinds), "name": str(), "id": str(), "down": str(), "up": str(), "unit": enum(speedUnits),
		"ping": str(), "amount": str(), "currency": str(), "error": str(), "conf": integer(),
	}, []string{"kind", "name", "id", "down", "up", "unit", "ping", "amount", "currency", "error", "conf"}))
}

func cardSchema() map[string]any {
	return array(object(map[string]any{
		"kind": enum(NewsCardKinds), "page": str(), "id": str(), "text": str(), "speaker": str(), "date": str(), "conf": integer(),
	}, []string{"kind", "page", "id", "text", "speaker", "date", "conf"}))
}

type shotOut struct {
	Kind     string  `json:"kind"`
	Name     string  `json:"name"`
	ID       string  `json:"id"`
	Down     string  `json:"down"`
	Up       string  `json:"up"`
	Unit     string  `json:"unit"`
	Ping     string  `json:"ping"`
	Amount   string  `json:"amount"`
	Currency string  `json:"currency"`
	Error    string  `json:"error"`
	Conf     float64 `json:"conf"`
}

type cardOut struct {
	Kind    string  `json:"kind"`
	Page    string  `json:"page"`
	ID      string  `json:"id"`
	Text    string  `json:"text"`
	Speaker string  `json:"speaker"`
	Date    string  `json:"date"`
	Conf    float64 `json:"conf"`
}

const (
	maxErrorRunes = 200
	maxHeadline   = 300 // the contract's
	maxMbps       = 10_000
	maxPingMS     = 60_000
	maxAmount     = 1e12
)

// screenshot checks the model's entry against the text it read in the
// image: a number that isn't there is dropped, so it can't invent one.
func screenshot(in []shotOut, ocr string, reg *entities.Registry, p *Problems) *core.Screenshot {
	if len(in) == 0 {
		return nil
	}
	o := in[0]
	if !oneOf(o.Kind, ScreenshotKinds) {
		p.drop("screenshot")
		return nil
	}
	s := &core.Screenshot{Kind: o.Kind, Confidence: clamp(percent(o.Conf), 0, 1, p), ErrorText: cut(hideNumbers(o.Error), maxErrorRunes)}
	if id, name, typ := named(o.ID, o.Name, reg); !strings.HasPrefix(typ, "person") {
		s.EntityID, s.EntityName = id, name
	}
	inImage := numbers(ocr)
	// scale 0: the unit couldn't be read, so the value means nothing.
	value := func(field, raw string, parse func(string) (float64, bool), scale, most float64) *float64 {
		if strings.TrimSpace(raw) == "" {
			return nil
		}
		v, ok := parse(raw)
		ok = ok && slices.ContainsFunc(inImage, func(t string) bool { n, ok := parse(t); return ok && n == v })
		if v *= scale; !ok || scale == 0 || v > most {
			p.drop(field)
			return nil
		}
		return &v
	}
	switch o.Kind {
	case core.ShotSpeedTest:
		unit := map[string]float64{"kbps": 0.001, "mbps": 1, "gbps": 1000}[o.Unit] // 0: not readable
		s.DownloadMbps = value("speed", o.Down, measure, unit, maxMbps)
		s.UploadMbps = value("speed", o.Up, measure, unit, maxMbps)
		s.PingMS = value("ping", o.Ping, measure, 1, maxPingMS)
	case core.ShotFailedPayment:
		read, unit := money, ""
		if u, err := currency.ParseISO(strings.TrimSpace(o.Currency)); err == nil {
			unit = u.String()
			if digits, _ := currency.Standard.Rounding(u); digits == 3 {
				read = measure // "12.500" Kuwaiti dinars are twelve and a half
			}
		}
		if s.Amount = value("amount", o.Amount, read, 1, maxAmount); s.Amount != nil {
			s.Currency = unit
		}
	}
	return s
}

// newsCard checks the model's entry against the text it read in the image
// (at least half of the headline's words, and the date's day and year) and
// keeps a speaker only when it is a public person: public holds the names
// the model or the registry says are.
func newsCard(in []cardOut, ocr string, public map[string]bool, reg *entities.Registry, p *Problems) *core.NewsCard {
	if len(in) == 0 {
		return nil
	}
	o := in[0]
	head := cut(hideNumbers(o.Text), maxHeadline)
	if !oneOf(o.Kind, NewsCardKinds) || !written(head, ocr) {
		p.drop("news_card")
		return nil
	}
	c := &core.NewsCard{Kind: o.Kind, Headline: head, Confidence: clamp(percent(o.Conf), 0, 1, p)}
	if id, name, typ := named(o.ID, o.Page, reg); typ != "person_private" {
		c.ClaimedID, c.ClaimedName = id, name
		// The name stays as written on the card: it may differ from the
		// registry's, and that can matter. A logo alone has the registry's.
		if page := cut(hideNumbers(o.Page), maxNameRunes); page != "" {
			c.ClaimedName = page
		}
	}
	if o.Speaker = strings.TrimSpace(o.Speaker); o.Speaker != "" {
		if id, name, typ := named("", o.Speaker, reg); isPublic(typ) || id == "" && public[textnorm.Normalize(o.Speaker)] {
			c.SpeakerID, c.SpeakerName = id, name
		} else {
			p.drop("speaker")
		}
	}
	if d := strings.TrimSpace(o.Date); d != "" {
		if printed(d, ocr) {
			c.PrintedDate = d
		} else {
			p.drop("date")
		}
	}
	return c
}

func isPublic(typ string) bool { return typ == "person_public" || typ == "position" }

// named links a name to the registry: its ID, name and type there, or "",
// the name as written and "".
func named(id, name string, reg *entities.Registry) (string, string, string) {
	name = strings.TrimSpace(name)
	if id = reg.Link(id, name); id != "" {
		if e, ok := reg.Get(id); ok {
			return id, e.Name, e.Type
		}
	}
	return "", cut(hideNumbers(name), maxNameRunes), ""
}

// longDigits is a run of digits as long as a phone, card, account or
// transfer number, as in the contract's checks.
var longDigits = regexp.MustCompile(`(?:[0-9\x{0660}-\x{0669}\x{06F0}-\x{06F9}][ \-]?){9,}`)

// hideNumbers masks e-mail addresses, phone numbers and other long numbers,
// whatever analysis.privacy says: these fields never carry a customer's.
func hideNumbers(s string) string {
	return strings.TrimSpace(longDigits.ReplaceAllString(textnorm.MaskPII(s), "[number] "))
}

var (
	numberRe = regexp.MustCompile(`[0-9]+(?:[.,][0-9]+)*`)
	// groupedRe is a number with spaces between its thousands.
	groupedRe = regexp.MustCompile(`\b[0-9]{1,3}(?: [0-9]{3})+\b`)
	digitsRe  = regexp.MustCompile(`[0-9]+`)
	thousands = regexp.MustCompile(`^[0-9]{1,3}(?:[.,][0-9]{3})+$`)
)

// western writes Arabic and Persian digits and separators as Western ones.
var western = strings.NewReplacer(
	"٠", "0", "١", "1", "٢", "2", "٣", "3", "٤", "4", "٥", "5", "٦", "6", "٧", "7", "٨", "8", "٩", "9",
	"۰", "0", "۱", "1", "۲", "2", "۳", "3", "۴", "4", "۵", "5", "۶", "6", "۷", "7", "۸", "8", "۹", "9",
	"٫", ".", "٬", ",", "\u00a0", " ", "\u202f", " ")

// numbers lists the numbers in a text, as written.
func numbers(s string) []string {
	s = western.Replace(s)
	return append(numberRe.FindAllString(s, -1), groupedRe.FindAllString(s, -1)...)
}

// one is the only number in a value, "" when there is none or more. Nine
// digits or more without a point or a comma are an account's, a phone's or
// a transfer's number, not a value.
func one(s string) string {
	s = western.Replace(s)
	n := ""
	if g := groupedRe.FindString(s); g != "" && !digitsRe.MatchString(strings.Replace(s, g, "", 1)) {
		n = strings.ReplaceAll(g, " ", "")
	} else if all := numberRe.FindAllString(s, -1); len(all) == 1 {
		n = all[0]
	}
	if len(n) > 8 && !strings.ContainsAny(n, ".,") {
		return ""
	}
	return n
}

// measure reads a speed or a ping: "87.4", "87,4", "1,024".
func measure(s string) (float64, bool) {
	n := one(s)
	if strings.Contains(n, ".") || thousands.MatchString(n) {
		n = strings.ReplaceAll(n, ",", "")
	}
	return number(strings.Replace(n, ",", ".", 1))
}

// money reads an amount, where three digits after a separator are thousands
// ("25,000", "25.000").
func money(s string) (float64, bool) {
	n := one(s)
	switch {
	case !strings.ContainsAny(n, ".,"):
	case thousands.MatchString(n):
		n = strings.NewReplacer(",", "", ".", "").Replace(n)
	default:
		// The last separator is the decimal one: "1,250.50", "12,5".
		i := strings.LastIndexAny(n, ".,")
		n = strings.NewReplacer(",", "", ".", "").Replace(n[:i]) + "." + n[i+1:]
	}
	return number(n)
}

func number(s string) (float64, bool) {
	v, err := strconv.ParseFloat(s, 64)
	return v, err == nil && s != ""
}

// written reports whether at least half of a headline's words are in the
// text read from the image: a headline in other words can't be compared
// with what the named page published.
func written(head, ocr string) bool {
	words := strings.Fields(textnorm.Normalize(head))
	if len(words) == 0 {
		return false
	}
	in := map[string]bool{}
	for _, w := range strings.Fields(textnorm.Normalize(ocr)) {
		in[w] = true
	}
	n := 0
	for _, w := range words {
		if in[w] {
			n++
		}
	}
	return 2*n >= len(words)
}

// printed reports whether a date is real and its day and year are in the
// text read from the image: a year the card doesn't show isn't filled in.
func printed(date, ocr string) bool {
	d, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return false
	}
	var day, year bool
	for _, t := range digitsRe.FindAllString(western.Replace(ocr), -1) {
		n, err := strconv.Atoi(t)
		if err != nil {
			continue
		}
		switch {
		case n == d.Day() && len(t) <= 2 && !day:
			day = true
		case n == d.Year(), len(t) == 2 && n == d.Year()%100:
			year = true
		}
	}
	return day && year
}
