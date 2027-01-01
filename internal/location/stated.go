package location

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	"github.com/nyaruka/phonenumbers"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// Observation is one thing an account states about where it is: a kind, a
// country and, for Iraq, maybe a governorate and a city. It never carries
// the text it came from.
type Observation struct {
	Kind        analysisv1.LocationSignalKind
	Country     string // ISO 3166-1 alpha-2
	Subdivision string // ISO 3166-2, such as IQ-BG
	City        string // the places list's English name
	// FlagLike: a flag, a nationality word, a country named in a bio without
	// a cue or in a handle, or a mobile number written the local way. It
	// counts only when no other stated observation disagrees (Decide).
	FlagLike bool
	// Sign is the rule that read it, for a person's check of the rules
	// (Explain). It isn't stored.
	Sign Sign
}

// Profile is what an account's own record states, as plain strings.
type Profile struct {
	DisplayName       string
	Handle            string
	Bio               string
	Links             []Link
	Phones            []string
	Addresses         []string
	StatedCountry     string
	StatedCountryCode string
	Location          Place
}

// Link is one of an account's links.
type Link struct {
	URL    string
	Domain string // the registrable domain, such as example.iq
	// TargetPlatform is set when the link points at a known platform; such
	// links say nothing about where the account is.
	TargetPlatform string
}

// Place is the location the platform states for an account.
type Place struct {
	Name, CountryCode, City, Address string
}

// field is where a text was read, which sets how its aliases count.
type field uint8

const (
	fieldBio field = iota
	fieldName
	fieldAddress // addresses and stated locations: no cue needed, no flags
)

// Stated reads everything an account's record states about where it is.
func (l *Lists) Stated(p Profile) []Observation {
	var obs []Observation
	if c := l.statedCountry(p); c != "" {
		obs = append(obs, Observation{Kind: kindStatedCountry, Country: c, Sign: SignCountry})
	}
	obs = append(obs, l.statedLocation(p.Location)...)
	for _, a := range p.Addresses {
		obs = append(obs, l.address(a, "", kindContactAddress)...)
	}
	obs = append(obs, l.phones(p)...)
	obs = append(obs, l.domains(p.Links)...)
	obs = append(obs, l.Bio(p.Bio)...)
	obs = append(obs, l.Name(p.DisplayName, p.Handle)...)
	obs = l.aloneInBio(p.Bio, obs)
	platformFirst(obs)
	return obs
}

// aloneInBio reads a country, or a large city abroad, that stands alone in a
// part of the bio. It beats the flags and nationality words of other
// countries: "Iraqi | Germany" is an Iraqi in Germany. Two such countries say
// nothing, and neither does Palestine, as its flag (Decide).
func (l *Lists) aloneInBio(bio string, obs []Observation) []Observation {
	home, by := "", SignBio
	for _, part := range strings.FieldsFunc(bio, func(r rune) bool {
		return r != ' ' && r != '\u200c' && !unicode.IsLetter(r) && !unicode.IsMark(r) && !unicode.IsDigit(r)
	}) {
		n := textnorm.Normalize(part)
		c := l.fullNames[n]
		if t := l.cities[n]; t != nil {
			c = t.country
			if t.added {
				by = SignNewName
			}
		}
		switch {
		case c == "" || c == home:
		case home != "":
			return obs
		default:
			home = c
			if l.onlyCued[n] {
				home = "-" // a name too, or a football club
			}
		}
	}
	if !l.countries[home] || home == "PS" {
		return obs
	}
	said := func(o Observation) bool { return o.Kind == kindBio && o.Sign != SignFlag && o.Country == home }
	if !slices.ContainsFunc(obs, said) {
		obs = append(obs, Observation{Kind: kindBio, Country: home, FlagLike: true, Sign: by})
	}
	if slices.ContainsFunc(obs, func(o Observation) bool { return o.Sign == SignFlag && o.Country != home }) {
		for i := range obs {
			obs[i].FlagLike = obs[i].FlagLike && !said(obs[i])
		}
	}
	return obs
}

// platformFirst: phone numbers and web addresses count like a flag when they
// say another country than the platform does, unless a place the account names
// says it with them. Many have a number or a shop abroad.
func platformFirst(obs []Observation) {
	platform := ""
	places := map[string]bool{}
	for _, o := range obs {
		switch o.Kind {
		case kindStatedCountry:
			platform = o.Country
		case kindContactAddress, kindStatedLocation, kindBio, kindName:
			places[o.Country] = places[o.Country] || !o.FlagLike
		}
	}
	for i, o := range obs {
		if (o.Kind == kindPhoneCode || o.Kind == kindWebDomain) && platform != "" && o.Country != platform && !places[o.Country] {
			obs[i].FlagLike = true
		}
	}
}

// Name reads a display name and a handle: places, country names, nationality
// words and flags. It is cheap enough to run on every commenter at ingest.
func (l *Lists) Name(name, handle string) []Observation {
	obs := l.text(name, fieldName, kindName)
	for _, o := range l.handle(handle) {
		if !slices.ContainsFunc(obs, func(n Observation) bool { n.Sign = o.Sign; return n == o }) {
			obs = append(obs, o)
		}
	}
	return obs
}

// handle reads an account's handle, such as "basra.news", "erbil_2024" or
// "shop.iq": the places its parts name, and Iraq. Only whole parts between
// dots, underscores and the like count: "iraq" inside a longer word says
// nothing, and letters mixed with digits are mostly made by the platform
// ("ali-iq7xz"). A country counts like a flag there: many handles carry the
// country they write about.
func (l *Lists) handle(s string) []Observation {
	s = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(s), "@"))
	parts := strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsMark(r) && !unicode.IsDigit(r) })
	if len(parts) == 0 {
		return nil
	}
	for i, p := range parts {
		// A name with a number behind it stays a name: "mosul2020".
		word := strings.TrimRightFunc(p, unicode.IsDigit)
		if word != p && len([]rune(word)) < 4 || strings.ContainsFunc(word, unicode.IsDigit) {
			word = "0" // says nothing, and keeps its neighbours apart
		}
		parts[i] = word
	}
	obs := l.text(strings.Join(parts, " "), fieldName, kindName)
	for i := range obs {
		obs[i].FlagLike = obs[i].FlagLike || obs[i].Subdivision == ""
		obs[i].Sign = SignHandle
	}
	// "shop.iq" ends as the country's domains do.
	if len(parts) > 1 && parts[len(parts)-1] == "iq" && !slices.ContainsFunc(obs, func(o Observation) bool { return o.Country == "IQ" }) {
		obs = append(obs, Observation{Kind: kindName, Country: "IQ", FlagLike: true, Sign: SignHandle})
	}
	return obs
}

// Bio reads a bio's places, country names, nationality words and flags.
// Phone numbers in it are read by Stated.
func (l *Lists) Bio(bio string) []Observation {
	return l.text(bio, fieldBio, kindBio)
}

func (l *Lists) text(s string, f field, kind analysisv1.LocationSignalKind) []Observation {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var obs []Observation
	for _, c := range l.flags(s) {
		obs = append(obs, Observation{Kind: kind, Country: c, FlagLike: true, Sign: SignFlag})
	}
	if f == fieldBio {
		s = addressRe.ReplaceAllString(s, " linkmark ")
	}
	hits := l.scan(s)
	l.townsOfTheirOwn(hits)
	for _, h := range hits {
		// Many quarters are parts of people's names too, so one that no person
		// has checked needs a word beside it in a name.
		if !h.cued && (h.t.cue || f == fieldName && h.t.added && !h.beside) || h.t.role == roleNationality && h.thing {
			continue
		}
		o := Observation{Kind: kind, Country: h.t.country, Subdivision: h.t.sub, City: h.t.city, Sign: h.sign(kind)}
		if h.campus {
			o.City = "" // it may lie outside the town
		}
		if h.by != "" && h.t.cue {
			o.Sign = h.by
		}
		switch h.t.role {
		case roleNationality:
			o.FlagLike, o.Sign = true, SignFlag
		case roleCountry:
			// "Iraq | Germany" in a bio is like two flags; "من العراق" or
			// "📍 Germany" is a statement.
			o.FlagLike = f == fieldBio && !h.cued
		}
		obs = append(obs, o)
	}
	return obs
}

// townsOfTheirOwn: a governorate's first city beside another of its towns
// stands for the governorate: "Karbala, Hindiya" is in Hindiya. Neither needs
// another cue then.
func (l *Lists) townsOfTheirOwn(hits []hit) {
	for i := 1; i < len(hits); i++ {
		a, b := &hits[i-1], &hits[i]
		if b.from-a.to > 1 || b.from-a.to == 1 && !b.cued || a.t.sub == "" || a.t.sub != b.t.sub {
			continue // not side by side, or not of one governorate
		}
		if l.capitals[b.t.sub] == b.t.city {
			a, b = b, a
		}
		if b.t.city == "" || a.t.city != "" && l.capitals[a.t.sub] != a.t.city || a.t.city == b.t.city {
			continue
		}
		a.cued, b.cued, a.campus = true, true, true
	}
}

// address reads an address or a stated location: places and country names,
// no cue needed, the most specific one for each country.
//
//   - Names that are also common words or people's names (Mansour, Yarmouk)
//     count only when the address names no other country, nor does country,
//     the platform's code for it: there is a Yarmouk quarter in Riyadh. They
//     give way to other governorates' names: "Basra, Mansour quarter" is in
//     Basra.
//   - A town beside its governorate's first city is the more specific one:
//     "Karbala, Hindiya" is in Hindiya.
//   - A large city abroad counts only when the address names nothing in Iraq:
//     a street or a shop is often called after one.
//   - Names in more than one governorate ("our branches: Baghdad, Basra")
//     give the country only.
func (l *Lists) address(s, country string, kind analysisv1.LocationSignalKind) []Observation {
	hits := l.scan(s)
	abroad := country != "" && country != "IQ"
	sure := map[string]bool{} // governorates named by other names
	iraq := slices.ContainsFunc(hits, func(h hit) bool { return h.t.country == "IQ" && !h.t.cue && h.t.role != roleNationality })
	for _, h := range hits {
		if h.t.role == roleCountry && h.t.country != "IQ" && (!h.t.abroad || !iraq) {
			abroad = true
		}
		if h.t.role == rolePlace && !h.t.cue {
			sure[h.t.sub] = true
		}
	}
	byCountry := map[string]int{}
	several := map[string]bool{}
	var obs []Observation
	for _, h := range hits {
		if h.t.role == roleNationality || h.t.abroad && iraq || h.t.role == rolePlace && h.t.cue && (abroad || len(sure) > 0 && !sure[h.t.sub]) {
			continue
		}
		o := Observation{Kind: kind, Country: h.t.country, Subdivision: h.t.sub, City: h.t.city, Sign: h.sign(kind)}
		i, seen := byCountry[o.Country]
		if !seen {
			byCountry[o.Country] = len(obs)
			obs = append(obs, o)
			continue
		}
		if a, b := obs[i].Subdivision, o.Subdivision; a != "" && b != "" && a != b {
			several[o.Country] = true
		}
		if specificity(o) > specificity(obs[i]) || o.City != "" && o.Subdivision == obs[i].Subdivision && l.capitals[o.Subdivision] == obs[i].City {
			obs[i] = o
		}
	}
	for i := range obs {
		if several[obs[i].Country] {
			obs[i].Subdivision, obs[i].City = "", ""
		}
	}
	return obs
}

func specificity(o Observation) int {
	switch {
	case o.City != "":
		return 2
	case o.Subdivision != "":
		return 1
	}
	return 0
}

// statedLocation reads the platform's location: its country code, and the
// places named in its city, name and address.
func (l *Lists) statedLocation(p Place) []Observation {
	var obs []Observation
	code := strings.ToUpper(strings.TrimSpace(p.CountryCode))
	if !l.countries[code] {
		code = ""
	}
	var named []Observation
	for _, s := range []string{p.City, p.Name, p.Address} {
		for _, o := range l.address(s, code, kindStatedLocation) {
			merged := false
			for i := range named {
				if named[i].Country == o.Country {
					if specificity(o) > specificity(named[i]) {
						named[i] = o
					}
					merged = true
				}
			}
			if !merged {
				named = append(named, o)
			}
		}
	}
	if code != "" {
		found := false
		for _, o := range named {
			found = found || o.Country == code
		}
		if !found {
			obs = append(obs, Observation{Kind: kindStatedLocation, Country: code, Sign: SignLocation})
		}
	}
	return append(obs, named...)
}

var (
	// bioPhoneRe: a full number written with + or 00, in Western,
	// Arabic-Indic or Persian digits, not inside a longer number.
	bioPhoneRe = regexp.MustCompile(`(?:^|[^0-9٠-٩۰-۹+])((?:\+|00)[0-9٠-٩۰-۹][0-9٠-٩۰-۹ ()\-.]{6,}[0-9٠-٩۰-۹])`)
	// whatsAppRe: a wa.me link's number, which is always international.
	whatsAppRe = regexp.MustCompile(`(?i)(?:wa\.me|api\.whatsapp\.com/send\?phone=)/?\+?([0-9]{8,15})`)
	// iraqiRe: an Iraqi mobile number with its country code but without + or
	// 00, as most are written: 964 770 123 4567, in Western digits.
	iraqiRe = regexp.MustCompile(`(?:^|[^0-9+])(964[ \-.]?0?7[3-9](?:[ \-.]?[0-9]){8})(?:[^0-9]|$)`)
	// localMobileRe: a mobile number as Iraqis write it: 0770 123 4567.
	// British ones look the same.
	localMobileRe = regexp.MustCompile(`(?:^|[^0-9+])07[3-9](?:[ \-.]?[0-9]){8}(?:[^0-9]|$)`)
)

// addressRe finds web addresses, e-mail addresses and other accounts' names in
// a bio: the places in them aren't the account's own.
var addressRe = regexp.MustCompile(`(?i)(?:https?://|www\.)\S+` +
	`|[a-z0-9._%+\-]*@[a-z0-9._\-]+` +
	`|\b(?:[a-z0-9\-]+\.)+(?:com|net|org|info|iq|krd|me|tv|io|co|ly|be|gl|ee|app|link|shop|store|online|news|site|bio|page|fm|am)\b(?:/\S*)?`)

// areaCodes are Iraq's landline codes and their governorates. Diyala's and
// Babil's aren't here: no source at hand confirmed them (1 Jan 2027).
var areaCodes = map[string]string{
	"1": "IQ-BG", "21": "IQ-SD", "23": "IQ-WA", "24": "IQ-AN", "32": "IQ-KA", "33": "IQ-NA", "36": "IQ-QA", "37": "IQ-MU",
	"40": "IQ-BA", "42": "IQ-DQ", "43": "IQ-MA", "50": "IQ-KI", "53": "IQ-SU", "60": "IQ-NI", "62": "IQ-DA", "66": "IQ-AR",
}

// phones reads the calling codes of the account's phone numbers: its contact
// phones, numbers in its bio and display name, and WhatsApp links. A full
// number says its country, an Iraqi landline its governorate too. An Iraqi
// mobile number is known without + or 00 by its country code, and written
// the local way only when the account also writes Arabic letters, Kurdish
// ones included; then it counts like a flag. Other local numbers say
// nothing certain. Numbers of several countries count like flags too, and for
// nothing when one of them can't be told. The numbers are not kept.
func (l *Lists) phones(p Profile) []Observation {
	type number struct {
		s  string
		by Sign
	}
	var nums []number
	for _, s := range p.Phones {
		nums = append(nums, number{s, SignPhone})
	}
	for _, m := range bioPhoneRe.FindAllStringSubmatch(p.Bio, -1) {
		nums = append(nums, number{m[1], SignPhone})
	}
	local := false
	for _, s := range append([]string{p.DisplayName, p.Bio}, p.Phones...) {
		s = westernDigits(s)
		for _, m := range iraqiRe.FindAllStringSubmatch(s, -1) {
			nums = append(nums, number{"+" + m[1], SignPhone964})
		}
		local = local || localMobileRe.MatchString(s)
	}
	for _, s := range append([]string{p.Bio}, linkURLs(p.Links)...) {
		for _, m := range whatsAppRe.FindAllStringSubmatch(s, -1) {
			if localMobileRe.MatchString(m[1]) {
				local = true
				continue
			}
			nums = append(nums, number{"+" + m[1], SignPhone})
		}
	}
	seen := map[string]bool{}
	codes := map[string]bool{} // the countries; "" for +1 and +7 when they give none
	var obs []Observation
	for _, n := range nums {
		d := digits(n.s)
		if d == "" || seen[d] {
			continue
		}
		seen[d] = true
		c, sub := l.phoneCountry(d)
		if c != "" || d[1] == '1' || d[1] == '7' {
			codes[c] = true
		}
		if c != "" {
			if sub != "" {
				n.by = SignLandline
			}
			obs = append(obs, Observation{Kind: kindPhoneCode, Country: c, Subdivision: sub, Sign: n.by})
		}
	}
	if local && writesArabic(append([]string{p.DisplayName, p.Bio}, p.Addresses...)) {
		obs = append(obs, Observation{Kind: kindPhoneCode, Country: "IQ", FlagLike: true, Sign: SignPhoneLocal})
		codes["IQ"] = true
	}
	if len(codes) > 1 {
		if codes[""] {
			return nil
		}
		for i := range obs {
			obs[i].FlagLike = true
		}
	}
	return obs
}

// westernDigits writes Arabic-Indic and Persian digits as 0 to 9.
func westernDigits(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= '٠' && r <= '٩':
			return '0' + r - '٠'
		case r >= '۰' && r <= '۹':
			return '0' + r - '۰'
		}
		return r
	}, s)
}

func writesArabic(texts []string) bool {
	return slices.ContainsFunc(texts, func(s string) bool {
		return strings.ContainsFunc(s, func(r rune) bool { return unicode.Is(unicode.Arabic, r) && unicode.IsLetter(r) })
	})
}

// digits returns "+" and the number's digits when it is written in full
// (+ or 00), else "".
func digits(s string) string {
	var b strings.Builder
	for _, r := range westernDigits(strings.TrimSpace(s)) {
		if r >= '0' && r <= '9' || r == '+' && b.Len() == 0 {
			b.WriteRune(r)
		}
	}
	d := b.String()
	switch {
	case strings.HasPrefix(d, "+"):
	case strings.HasPrefix(d, "00"):
		d = "+" + d[2:]
	default:
		return ""
	}
	if len(d) < 9 {
		return ""
	}
	return d
}

// phoneCountry is the country of a full number: the number's own region
// when it is valid, else its calling code's country. A code shared with
// small territories (+44 with Jersey) gives its main country; +1 (the US,
// Canada, the Caribbean) and +7 (Russia, Kazakhstan) give none. sub is the
// governorate of a valid Iraqi landline number.
func (l *Lists) phoneCountry(num string) (region, sub string) {
	n, err := phonenumbers.Parse(num, "")
	if err != nil {
		return "", ""
	}
	region = phonenumbers.GetRegionCodeForNumber(n)
	if !l.countries[region] {
		region = ""
		switch cc := int(n.GetCountryCode()); cc {
		case 1, 7:
		default:
			region = phonenumbers.GetRegionCodeForCountryCode(cc)
		}
	}
	if !l.countries[region] {
		return "", ""
	}
	if region == "IQ" && phonenumbers.GetNumberType(n) == phonenumbers.FIXED_LINE {
		// Baghdad's code is the only one of one digit; none of the others
		// begins with 1.
		for code, g := range areaCodes {
			if strings.HasPrefix(phonenumbers.GetNationalSignificantNumber(n), code) {
				sub = g
			}
		}
	}
	return region, sub
}

func linkURLs(links []Link) []string {
	out := make([]string, 0, len(links))
	for _, k := range links {
		out = append(out, k.URL)
	}
	return out
}

// domains reads the country web domains of the account's own sites (.iq).
// Links to platforms and link services, and domains used worldwide (.tv,
// .io), say nothing, and neither does a name of one or two letters, which is
// mostly a link service too (rb.gy).
func (l *Lists) domains(links []Link) []Observation {
	seen := map[string]bool{}
	var obs []Observation
	for _, k := range links {
		if k.TargetPlatform != "" {
			continue
		}
		d := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(k.Domain)), ".")
		if d == "" {
			if u, err := url.Parse(k.URL); err == nil {
				d = strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
			}
		}
		if d == "" || seen[d] || l.linkService(d) {
			continue
		}
		seen[d] = true
		tld := d[strings.LastIndexByte(d, '.')+1:]
		if tld == d || l.genericDomains[tld] {
			continue
		}
		code, by := strings.ToUpper(tld), SignDomain
		switch code {
		case "UK":
			code = "GB"
		case "KRD": // the Kurdistan Region's own
			code, by = "IQ", SignKRD
		}
		if name := strings.TrimSuffix(d, "."+tld); len(name) < 3 && code != "IQ" {
			continue
		}
		if len(code) == 2 && l.countries[code] {
			obs = append(obs, Observation{Kind: kindWebDomain, Country: code, Sign: by})
		}
	}
	return obs
}

func (l *Lists) linkService(d string) bool {
	for {
		if l.linkServices[d] {
			return true
		}
		i := strings.IndexByte(d, '.')
		if i < 0 {
			return false
		}
		d = d[i+1:]
	}
}

// flags reads the country flags in a text: two regional-indicator letters
// (🇮🇶), and England's, Scotland's and Wales's tag flags as GB.
func (l *Lists) flags(s string) []string {
	rs := []rune(s)
	var out []string
	for i := 0; i+1 < len(rs); i++ {
		a, b := rs[i], rs[i+1]
		switch {
		case isRegional(a) && isRegional(b):
			code := string([]rune{'A' + a - 0x1F1E6, 'A' + b - 0x1F1E6})
			if l.countries[code] {
				out = append(out, code)
			}
			i++
		case a == 0x1F3F4 && b == 0xE0067 && i+2 < len(rs) && rs[i+2] == 0xE0062:
			out = append(out, "GB")
			i += 2
		}
	}
	return out
}

func isRegional(r rune) bool { return r >= 0x1F1E6 && r <= 0x1F1FF }

const (
	kindStatedCountry  = analysisv1.LocationSignalKind_LOCATION_SIGNAL_KIND_STATED_COUNTRY
	kindContactAddress = analysisv1.LocationSignalKind_LOCATION_SIGNAL_KIND_CONTACT_ADDRESS
	kindBio            = analysisv1.LocationSignalKind_LOCATION_SIGNAL_KIND_BIO
	kindName           = analysisv1.LocationSignalKind_LOCATION_SIGNAL_KIND_NAME
	kindPhoneCode      = analysisv1.LocationSignalKind_LOCATION_SIGNAL_KIND_PHONE_CODE
	kindWebDomain      = analysisv1.LocationSignalKind_LOCATION_SIGNAL_KIND_WEB_DOMAIN
	kindStatedLocation = analysisv1.LocationSignalKind_LOCATION_SIGNAL_KIND_STATED_LOCATION
)
