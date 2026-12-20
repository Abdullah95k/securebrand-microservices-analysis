package location

import (
	"net/url"
	"regexp"
	"strings"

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
	// FlagLike: a flag, a nationality word, or a country named in a bio
	// without a cue. It counts only when no other stated observation
	// disagrees (Decide).
	FlagLike bool
}

// Profile is what an account's own record states, as plain strings.
type Profile struct {
	DisplayName       string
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
	if c := strings.ToUpper(strings.TrimSpace(p.StatedCountryCode)); l.countries[c] {
		obs = append(obs, Observation{Kind: kindStatedCountry, Country: c})
	} else if c, ok := l.fullNames[textnorm.Normalize(p.StatedCountry)]; ok {
		obs = append(obs, Observation{Kind: kindStatedCountry, Country: c})
	}
	obs = append(obs, l.statedLocation(p.Location)...)
	for _, a := range p.Addresses {
		obs = append(obs, l.address(a, kindContactAddress)...)
	}
	obs = append(obs, l.phones(p)...)
	obs = append(obs, l.domains(p.Links)...)
	obs = append(obs, l.Bio(p.Bio)...)
	obs = append(obs, l.Name(p.DisplayName)...)
	return obs
}

// Name reads a display name: places, country names, nationality words and
// flags. It is cheap enough to run on every commenter at ingest.
func (l *Lists) Name(name string) []Observation {
	return l.text(name, fieldName, kindName)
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
		obs = append(obs, Observation{Kind: kind, Country: c, FlagLike: true})
	}
	for _, h := range l.scan(s) {
		if h.t.cue && !h.cued {
			continue
		}
		o := Observation{Kind: kind, Country: h.t.country, Subdivision: h.t.sub, City: h.t.city}
		switch h.t.role {
		case roleNationality:
			o.FlagLike = true
		case roleCountry:
			// "Iraq | Germany" in a bio is like two flags; "من العراق" or
			// "📍 Germany" is a statement.
			o.FlagLike = f == fieldBio && !h.cued
		}
		obs = append(obs, o)
	}
	return obs
}

// address reads an address or a stated location: places and country names,
// no cue needed, the most specific one for each country.
func (l *Lists) address(s string, kind analysisv1.LocationSignalKind) []Observation {
	byCountry := map[string]int{}
	var obs []Observation
	for _, h := range l.scan(s) {
		if h.t.role == roleNationality {
			continue
		}
		o := Observation{Kind: kind, Country: h.t.country, Subdivision: h.t.sub, City: h.t.city}
		i, seen := byCountry[o.Country]
		switch {
		case !seen:
			byCountry[o.Country] = len(obs)
			obs = append(obs, o)
		case specificity(o) > specificity(obs[i]):
			obs[i] = o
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
		for _, o := range l.address(s, kindStatedLocation) {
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
			obs = append(obs, Observation{Kind: kindStatedLocation, Country: code})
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
)

// phones reads the calling codes of the account's full phone numbers: its
// contact phones, numbers in its bio and WhatsApp links. A number without +
// or 00 is local and says nothing certain. The numbers are not kept.
func (l *Lists) phones(p Profile) []Observation {
	var nums []string
	nums = append(nums, p.Phones...)
	for _, m := range bioPhoneRe.FindAllStringSubmatch(p.Bio, -1) {
		nums = append(nums, m[1])
	}
	for _, s := range append([]string{p.Bio}, linkURLs(p.Links)...) {
		for _, m := range whatsAppRe.FindAllStringSubmatch(s, -1) {
			nums = append(nums, "+"+m[1])
		}
	}
	seen := map[string]bool{}
	var obs []Observation
	for _, n := range nums {
		d := digits(n)
		if d == "" || seen[d] {
			continue
		}
		seen[d] = true
		if c := l.phoneCountry(d); c != "" {
			obs = append(obs, Observation{Kind: kindPhoneCode, Country: c})
		}
	}
	return obs
}

// digits returns "+" and the number's digits when it is written in full
// (+ or 00), else "".
func digits(s string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r >= '٠' && r <= '٩':
			b.WriteRune('0' + r - '٠')
		case r >= '۰' && r <= '۹':
			b.WriteRune('0' + r - '۰')
		case r == '+' && b.Len() == 0:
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
// Canada, the Caribbean) and +7 (Russia, Kazakhstan) give none.
func (l *Lists) phoneCountry(num string) string {
	n, err := phonenumbers.Parse(num, "")
	if err != nil {
		return ""
	}
	region := phonenumbers.GetRegionCodeForNumber(n)
	if !l.countries[region] {
		region = ""
		switch cc := int(n.GetCountryCode()); cc {
		case 1, 7:
		default:
			region = phonenumbers.GetRegionCodeForCountryCode(cc)
		}
	}
	if !l.countries[region] {
		return ""
	}
	return region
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
// .io), say nothing.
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
		code := strings.ToUpper(tld)
		if code == "UK" {
			code = "GB"
		}
		if len(code) == 2 && l.countries[code] {
			obs = append(obs, Observation{Kind: kindWebDomain, Country: code})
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
