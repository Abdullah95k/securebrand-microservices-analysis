package qr

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/nyaruka/phonenumbers"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

// maxText caps the characters kept of a name or a text; a link is kept
// whole, since a shortened one leads nowhere.
const maxText = 300

// region is where a number written without its country code is from.
const region = "IQ"

// Code is what one QR code holds.
type Code = core.QRCode

func same(c, d Code) bool {
	return c.Kind == d.Kind && c.Content == d.Content && c.Phone == d.Phone && c.MerchantID == d.MerchantID
}

// Add appends the codes that aren't in the list yet, up to MaxCodes.
func Add(list []Code, more ...Code) []Code {
next:
	for _, c := range more {
		if len(list) >= MaxCodes {
			break
		}
		for _, d := range list {
			if same(c, d) {
				continue next
			}
		}
		list = append(list, c)
	}
	return list
}

var (
	// secretRe finds a two-factor secret, also inside a link.
	secretRe = regexp.MustCompile(`(?i)otpauth(-migration)?(:|%3a)`)
	// wifiRe finds a whole Wi-Fi code inside another text.
	wifiRe   = regexp.MustCompile(`(?i)wifi:[a-z]+:`)
	schemeRe = regexp.MustCompile(`^(?i)[a-z][a-z0-9+.\-]*://.`)
	phoneRe  = regexp.MustCompile(`^(\+|0)[0-9 ().\-]{6,24}$`)
	hostRe   = regexp.MustCompile(`^(?i)([a-z0-9]([a-z0-9\-]*[a-z0-9])?\.)+[a-z]{2,}(:[0-9]+)?([/?#]\S*)?$`)
	numberRe = regexp.MustCompile(`[0-9]{7,}`)
)

// Parse says what a code's text holds.
func Parse(text string) Code {
	text = clean(text)
	low := strings.ToLower(text)
	switch {
	case text == "", secretRe.MatchString(text):
		return Code{Kind: core.QROther, Withheld: true}
	case strings.HasPrefix(low, "wifi:"):
		return wifi(text[len("wifi:"):])
	case wifiRe.MatchString(text):
		return Code{Kind: core.QROther, Withheld: true}
	case strings.HasPrefix(low, "begin:vcard"):
		return card(vcardPhones(text))
	case strings.HasPrefix(low, "mecard:"):
		var nums []string
		for _, f := range fields(text[len("mecard:"):]) {
			if f.key == "tel" {
				nums = append(nums, f.value)
			}
		}
		return card(nums)
	case strings.HasPrefix(low, "tel:"):
		return phone(text[len("tel:"):], false)
	case strings.HasPrefix(low, "sms:"), strings.HasPrefix(low, "smsto:"), strings.HasPrefix(low, "mmsto:"):
		n := text[strings.Index(text, ":")+1:]
		num, message := n, ""
		if i := strings.IndexAny(n, ":?;"); i >= 0 {
			num, message = n[:i], n[i+1:]
		}
		return phone(num, message != "")
	case strings.HasPrefix(low, "urlto:"):
		// URLTO:title:address
		rest := text[len("urlto:"):]
		if i := strings.Index(rest, ":"); i >= 0 && !strings.HasPrefix(rest[i:], "://") {
			rest = rest[i+1:]
		}
		return Parse(rest)
	case strings.HasPrefix(text, "000201"):
		return payment(text)
	case schemeRe.MatchString(text):
		return link(text, text)
	case !strings.ContainsAny(text, " @") && hostRe.MatchString(text) && knownSuffix(text):
		return link(text, "http://"+text)
	case phoneRe.MatchString(western(text)):
		if p := E164(text); p != "" {
			return Code{Kind: core.QRPhone, Phone: p}
		}
	}
	return other(text)
}

// clean leaves out what a text column or a reader can't take: invalid
// UTF-8 and control characters, except line breaks.
func clean(s string) string {
	s = strings.ToValidUTF8(s, "")
	s = strings.Map(func(r rune) rune {
		if r != '\n' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	return strings.TrimSpace(s)
}

func other(text string) Code {
	c := Code{Kind: core.QROther}
	c.Content, c.Withheld = cut(text)
	return c
}

func cut(s string) (string, bool) {
	if utf8.RuneCountInString(s) <= maxText {
		return s, false
	}
	return strings.TrimSpace(string([]rune(s)[:maxText])), true
}

// phone is a telephone code. A short number or a USSD code has no
// international form: it goes out as text.
func phone(num string, more bool) Code {
	if u, err := url.PathUnescape(num); err == nil {
		num = u
	}
	num = strings.TrimSpace(num)
	if p := E164(num); p != "" {
		return Code{Kind: core.QRPhone, Phone: p, Withheld: more}
	}
	c := other(num)
	c.Withheld = c.Withheld || more || num == ""
	return c
}

// card is a contact card: its first number, nothing else of it.
func card(nums []string) Code {
	for _, n := range nums {
		if p := E164(n); p != "" {
			return Code{Kind: core.QRPhone, Phone: p, Withheld: true}
		}
	}
	return Code{Kind: core.QROther, Withheld: true}
}

// vcardPhones reads the TEL lines: "TEL:+964...", "TEL;TYPE=CELL:...",
// "item1.TEL;VALUE=uri:tel:+964...".
func vcardPhones(text string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		name, _, _ = strings.Cut(strings.ToLower(name), ";")
		if i := strings.LastIndex(name, "."); i >= 0 {
			name = name[i+1:]
		}
		if strings.TrimSpace(name) == "tel" {
			value = strings.TrimSpace(value)
			if len(value) > 4 && strings.EqualFold(value[:4], "tel:") {
				value = value[4:]
			}
			out = append(out, value)
		}
	}
	return out
}

// wifi keeps the network's name only.
func wifi(s string) Code {
	c := Code{Kind: core.QRWiFi}
	for _, f := range fields(s) {
		switch {
		case f.key == "s" && c.Content == "":
			c.Content, _ = cut(f.value)
		case f.key == "t" || f.key == "h" || f.value == "":
			// How it is protected, or whether it is hidden: said nowhere,
			// and worth nothing.
		default:
			c.Withheld = true
		}
	}
	// A name written to look like a code, or none.
	if c.Content == "" || wifiRe.MatchString(c.Content) || secretRe.MatchString(c.Content) {
		c.Content, c.Withheld = "", true
	}
	return c
}

type field struct{ key, value string }

// fields splits "K:value;K:value;;", where a backslash makes the next
// character part of the value.
func fields(s string) []field {
	var out []field
	var b strings.Builder
	key, inValue := "", false
	end := func() {
		if inValue {
			out = append(out, field{key, b.String()})
		}
		key, inValue = "", false
		b.Reset()
	}
	esc := false
	for _, r := range s {
		switch {
		case esc:
			b.WriteRune(r)
			esc = false
		case r == '\\':
			esc = true
		case r == ';':
			end()
		case r == ':' && !inValue:
			key, inValue = strings.ToLower(strings.TrimSpace(b.String())), true
			b.Reset()
		default:
			b.WriteRune(r)
		}
	}
	end()
	return out
}

// link keeps the address as the code has it, except a user name and
// password in it. It is never opened.
func link(text, full string) Code {
	c := Code{Kind: core.QRLink, Content: text}
	u, err := url.Parse(full)
	if err != nil {
		return c
	}
	if u.User != nil {
		u.User = nil
		c.Content, c.Withheld = u.String(), true
	}
	if s := strings.ToLower(u.Scheme); s == "http" || s == "https" {
		c.Domain = domain(u.Hostname())
	}
	c.Phone = linkPhone(u, c.Domain)
	return c
}

// linkPhone is the number a messenger link opens a chat with:
// wa.me/964..., api.whatsapp.com/send?phone=..., whatsapp://send?phone=...,
// viber://chat?number=...
func linkPhone(u *url.URL, domain string) string {
	q, n := u.Query(), ""
	switch scheme := strings.ToLower(u.Scheme); {
	case domain == "wa.me":
		n, _, _ = strings.Cut(strings.Trim(u.Path, "/"), "/")
		if n == "" {
			n = q.Get("phone")
		}
	case domain == "whatsapp.com" || scheme == "whatsapp":
		n = q.Get("phone")
	case scheme == "viber":
		n = q.Get("number")
	}
	// These links want the full number, with or without the plus (which a
	// query turns into a space).
	n = strings.TrimLeft(strings.TrimSpace(n), "+0")
	if !numberRe.MatchString(strings.NewReplacer(" ", "", "-", "").Replace(n)) {
		return ""
	}
	return E164("+" + n)
}

// domain is a host's registrable domain in its ASCII form; "" for an IP
// address or a name nobody can register.
func domain(host string) string {
	h, err := idna.Lookup.ToASCII(strings.TrimSuffix(host, "."))
	if err != nil {
		return ""
	}
	if last := h[strings.LastIndex(h, ".")+1:]; last == "" || strings.Trim(last, "0123456789") == "" {
		return ""
	}
	d, err := publicsuffix.EffectiveTLDPlusOne(strings.ToLower(h))
	if err != nil {
		return ""
	}
	return d
}

// knownSuffix tells an address written without http:// from a file name or
// a version number.
func knownSuffix(s string) bool {
	host := s
	if i := strings.IndexAny(host, "/:?#"); i >= 0 {
		host = host[:i]
	}
	_, icann := publicsuffix.PublicSuffix(strings.ToLower(host))
	return icann
}

// E164 is a number in international form, or "" when it isn't a valid
// number. One without a country code is read as an Iraqi one.
func E164(s string) string {
	s = western(strings.TrimSpace(s))
	if strings.HasPrefix(s, "00") {
		s = "+" + s[2:]
	}
	// Letters would be read as keys of a telephone, and * and # are codes
	// for the network.
	if s == "" || strings.Trim(s, "+0123456789 ().-/\u00a0") != "" {
		return ""
	}
	n, err := phonenumbers.Parse(s, region)
	if err != nil || !phonenumbers.IsValidNumber(n) {
		return ""
	}
	return phonenumbers.Format(n, phonenumbers.E164)
}

// western writes Arabic and Persian digits as 0 to 9.
func western(s string) string {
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

// payment reads a standard payment code (EMV): the shop's name and number.
// A code between two people names a person, not a shop: it says so by
// having no business category, and then nothing of it is kept.
func payment(text string) Code {
	c := Code{Kind: core.QRPayment, Withheld: true}
	tags, ok := tlv(text)
	if !ok {
		return c
	}
	if cat := tags.get("52"); cat == "" || strings.Trim(cat, "0") == "" {
		return c
	}
	c.Content, _ = cut(tags.get("59"))
	if wifiRe.MatchString(c.Content) {
		c.Content = ""
	}
	// 26 to 51 hold one scheme's account each, its shop number inside; 02
	// to 25 are the card schemes' own numbers.
	for _, t := range tags {
		n, _ := strconv.Atoi(t.id)
		if n < 26 || n > 51 {
			continue
		}
		if sub, ok := tlv(t.value); ok {
			for _, id := range []string{"01", "02", "03"} {
				if v := sub.get(id); v != "" {
					c.MerchantID = v
					return c
				}
			}
		}
	}
	for _, t := range tags {
		if n, _ := strconv.Atoi(t.id); n >= 2 && n <= 25 {
			c.MerchantID = t.value
			break
		}
	}
	return c
}

type tag struct{ id, value string }

type tagList []tag

func (l tagList) get(id string) string {
	for _, t := range l {
		if t.id == id {
			return strings.TrimSpace(t.value)
		}
	}
	return ""
}

// tlv reads two digits of tag, two of length, then the value, repeated.
func tlv(s string) (tagList, bool) {
	r := []rune(s)
	var out tagList
	for i := 0; i < len(r); {
		if i+4 > len(r) {
			return nil, false
		}
		n, err := strconv.Atoi(string(r[i+2 : i+4]))
		if err != nil || n < 0 || i+4+n > len(r) || r[i] < '0' || r[i] > '9' || r[i+1] < '0' || r[i+1] > '9' {
			return nil, false
		}
		out = append(out, tag{string(r[i : i+2]), string(r[i+4 : i+4+n])})
		i += 4 + n
	}
	return out, len(out) > 0
}
