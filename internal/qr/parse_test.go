package qr

import (
	"strings"
	"testing"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// A shop's payment code, and the same without its business category.
const (
	shopCode   = "00020101021126340017iq.example.wallet0109SHOP123455204581253033685404" + "50005802IQ5909My Kebab!6007Baghdad63041234"
	personCode = "00020101021126360017iq.example.wallet01110770123456753033685802IQ5909Ali Karim6007Baghdad63041234"
)

func TestParse(t *testing.T) {
	long := strings.Repeat("نص ", 200)
	for text, want := range map[string]Code{
		// Links.
		"https://example.iq/offer?id=1":           {Kind: core.QRLink, Content: "https://example.iq/offer?id=1", Domain: "example.iq"},
		"HTTP://Shop.Example.COM.IQ/a":            {Kind: core.QRLink, Content: "HTTP://Shop.Example.COM.IQ/a", Domain: "example.com.iq"},
		"www.example.iq":                          {Kind: core.QRLink, Content: "www.example.iq", Domain: "example.iq"},
		"example.iq/menu":                         {Kind: core.QRLink, Content: "example.iq/menu", Domain: "example.iq"},
		"URLTO:Our site:https://example.iq":       {Kind: core.QRLink, Content: "https://example.iq", Domain: "example.iq"},
		"http://192.168.1.4/login":                {Kind: core.QRLink, Content: "http://192.168.1.4/login"},
		"https://ali:secret@example.iq/x":         {Kind: core.QRLink, Content: "https://example.iq/x", Domain: "example.iq", Withheld: true},
		"https://wa.me/9647701234567?text=hi":     {Kind: core.QRLink, Content: "https://wa.me/9647701234567?text=hi", Domain: "wa.me", Phone: "+9647701234567"},
		"https://wa.me/message/ABC1234567":        {Kind: core.QRLink, Content: "https://wa.me/message/ABC1234567", Domain: "wa.me"},
		"https://wa.me/qr/ABC":                    {Kind: core.QRLink, Content: "https://wa.me/qr/ABC", Domain: "wa.me"},
		"whatsapp://send?phone=+9647701234567":    {Kind: core.QRLink, Content: "whatsapp://send?phone=+9647701234567", Phone: "+9647701234567"},
		"viber://chat?number=%2B9647701234567":    {Kind: core.QRLink, Content: "viber://chat?number=%2B9647701234567", Phone: "+9647701234567"},
		"https://api.whatsapp.com/send?phone=123": {Kind: core.QRLink, Content: "https://api.whatsapp.com/send?phone=123", Domain: "whatsapp.com"},
		// Numbers.
		"tel:+964 770 123 4567":        {Kind: core.QRPhone, Phone: "+9647701234567"},
		"TEL:07701234567":              {Kind: core.QRPhone, Phone: "+9647701234567"},
		"tel:%2B9647701234567":         {Kind: core.QRPhone, Phone: "+9647701234567"},
		"tel:00971501234567":           {Kind: core.QRPhone, Phone: "+971501234567"},
		"٠٧٧٠١٢٣٤٥٦٧":                  {Kind: core.QRPhone, Phone: "+9647701234567"},
		"0770 123 4567":                {Kind: core.QRPhone, Phone: "+9647701234567"},
		"tel:*123#":                    {Kind: core.QROther, Content: "*123#"},
		"tel:6234":                     {Kind: core.QROther, Content: "6234"},
		"tel:":                         {Kind: core.QROther, Withheld: true},
		"SMSTO:+9647701234567:join me": {Kind: core.QRPhone, Phone: "+9647701234567", Withheld: true},
		"sms:3000?body=SUB":            {Kind: core.QROther, Content: "3000", Withheld: true},
		"12345678":                     {Kind: core.QROther, Content: "12345678"},
		// Contact cards: the number, never the name.
		"BEGIN:VCARD\r\nVERSION:3.0\r\nN:Karim;Ali\r\nitem1.TEL;TYPE=CELL:0770 123 4567\r\nEND:VCARD": {Kind: core.QRPhone, Phone: "+9647701234567", Withheld: true},
		"BEGIN:VCARD\nFN:Ali\nTEL;VALUE=uri:tel:+964-770-123-4567\nEND:VCARD":                         {Kind: core.QRPhone, Phone: "+9647701234567", Withheld: true},
		"BEGIN:VCARD\nFN:Ali\nEND:VCARD":                                                              {Kind: core.QROther, Withheld: true},
		"MECARD:N:Karim,Ali;TEL:+9647701234567;;":                                                     {Kind: core.QRPhone, Phone: "+9647701234567", Withheld: true},
		// Wi-Fi: the network, never the password.
		`WIFI:T:WPA;S:Cafe\;Baghdad;P:pass\;word;;`: {Kind: core.QRWiFi, Content: "Cafe;Baghdad", Withheld: true},
		"WIFI:S:Open Cafe;T:nopass;;":               {Kind: core.QRWiFi, Content: "Open Cafe"},
		"wifi:P:secret;;":                           {Kind: core.QRWiFi, Withheld: true},
		"WIFI:S:WIFI\\:T\\:WPA;P:x;;":               {Kind: core.QRWiFi, Withheld: true},
		"our wifi:T:WPA;S:Cafe;P:secret;;":          {Kind: core.QROther, Withheld: true},
		// Login secrets.
		"otpauth://totp/Bank:ali?secret=ABC":            {Kind: core.QROther, Withheld: true},
		"otpauth-migration://offline?data=ABC":          {Kind: core.QROther, Withheld: true},
		"https://example.iq/?u=otpauth%3A//totp/x":      {Kind: core.QROther, Withheld: true},
		"WIFI:S:otpauth\\://totp/x?secret=A;T:nopass;;": {Kind: core.QRWiFi, Withheld: true},
		// Payment.
		shopCode:         {Kind: core.QRPayment, Content: "My Kebab!", MerchantID: "SHOP12345", Withheld: true},
		personCode:       {Kind: core.QRPayment, Withheld: true},
		"000201garbled!": {Kind: core.QRPayment, Withheld: true},
		// The rest.
		"مرحبا\x00 بكم\x07":  {Kind: core.QROther, Content: "مرحبا بكم"},
		"file.txt":           {Kind: core.QROther, Content: "file.txt"},
		"v1.2.3":             {Kind: core.QROther, Content: "v1.2.3"},
		"info@example.iq":    {Kind: core.QROther, Content: "info@example.iq"},
		"mailto:a@b.iq":      {Kind: core.QROther, Content: "mailto:a@b.iq"},
		long:                 {Kind: core.QROther, Content: strings.TrimSpace(string([]rune(long)[:300])), Withheld: true},
		"\x01\x02":           {Kind: core.QROther, Withheld: true},
		"bitcoin:1BoatSLRHt": {Kind: core.QROther, Content: "bitcoin:1BoatSLRHt"},
	} {
		got := Parse(text)
		if got != want {
			t.Errorf("%q:\n got %+v\nwant %+v", text, got, want)
		}
		for _, secret := range []string{"secret", "pass;word", "Karim"} {
			if strings.Contains(got.Content, secret) {
				t.Errorf("%q: kept %q", text, secret)
			}
		}
	}
}

// What Parse returns always fits the contract, whatever the code holds.
func FuzzParse(f *testing.F) {
	for _, s := range []string{shopCode, personCode, "WIFI:S:a;P:b;;", "tel:+9647701234567", "https://wa.me/9647701234567", "BEGIN:VCARD\nTEL:1",
		"0002010102115204581259", "sms:1:2", "urlto:urlto:x", "wifi:s:wifi:a:b;;", "http://[::1", "otpauth", "URLTO::", "example.iq"} {
		f.Add(s)
	}
	kinds := map[string]analysisv1.QrKind{core.QRLink: 1, core.QRPhone: 2, core.QRPayment: 3, core.QRWiFi: 4, core.QROther: 5}
	f.Fuzz(func(t *testing.T, s string) {
		c := Parse(s)
		ev := &analysisv1.MediaAnalysis{QrCodes: []*analysisv1.QrCode{{Kind: kinds[c.Kind], Content: c.Content, Domain: c.Domain,
			Phone: c.Phone, MerchantId: c.MerchantID, ContentWithheld: c.Withheld}}}
		// The rest of the record is empty, so it has other faults.
		if err := conformance.MediaAnalysis(ev, conformance.Options{}); err != nil && strings.Contains(err.Error(), "qr_codes") {
			t.Fatalf("%q: %+v: %v", s, c, err)
		}
	})
}

func TestAdd(t *testing.T) {
	a := Code{Kind: core.QRLink, Content: "https://example.iq"}
	later := a
	later.FrameMS = 2000
	if got := Add(nil, a, later, Code{Kind: core.QROther, Withheld: true}, Code{Kind: core.QROther, Withheld: true}); len(got) != 2 || got[0] != a {
		t.Fatalf("%+v", got)
	}
	var many []Code
	for i := range 30 {
		many = append(many, Code{Kind: core.QROther, Content: strings.Repeat("x", i+1)})
	}
	if got := Add(nil, many...); len(got) != MaxCodes {
		t.Fatalf("%d codes kept", len(got))
	}
}
