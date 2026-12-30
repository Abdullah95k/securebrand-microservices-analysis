package prompt

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
)

func cardReg() *entities.Registry {
	return entities.New([]entities.Entity{
		{ID: "asiacell", Name: "Asiacell", NameAR: "آسياسيل", Type: "brand"},
		{ID: "outlet", Name: "Example News", NameAR: "وكالة المثال", Type: "media_outlet"},
		{ID: "minister", Name: "The Minister", NameAR: "الوزير", Type: "position"},
		{ID: "someone", Name: "Someone Private", Type: "person_private"},
	}, nil, nil)
}

// parse sends one entry through ParseMedia as the model would write it.
func parse(t *testing.T, ocr, key string, entry map[string]any, ents ...map[string]any) (core.MediaResult, []string) {
	t.Helper()
	if ents == nil {
		ents = []map[string]any{}
	}
	raw, err := json.Marshal(map[string]any{"ocr": ocr, "sent": "neutral", "ents": ents, "topics": []string{"other"}, key: []any{entry}})
	if err != nil {
		t.Fatal(err)
	}
	r, p, err := ParseMedia(string(raw), tax(t), cardReg())
	if err != nil {
		t.Fatal(err)
	}
	return r, p.Dropped
}

// With both switches off the request is the one before D-109; each switch
// adds its own question and field, and its own version.
func TestMediaParts(t *testing.T) {
	versions := map[string]bool{}
	for _, c := range []struct {
		parts            MediaParts
		shot, card, logo bool
	}{{}, {MediaParts{Screenshots: true}, true, false, false}, {MediaParts{NewsCards: true}, false, true, false},
		{MediaParts{Screenshots: true, NewsCards: true}, true, true, false}, {MediaParts{LogoTypes: true}, false, false, true},
		{MediaParts{Screenshots: true, NewsCards: true, LogoTypes: true}, true, true, true}} {
		sys := MediaSystem(tax(t), c.parts)
		_, schema := decode(t, MediaSchema(tax(t), c.parts))
		if strings.Contains(sys, "\n- shot: ") != c.shot || strings.Contains(sys, "\n- card: ") != c.card ||
			strings.Contains(schema, `"shot":{`) != c.shot || strings.Contains(schema, `"card":{`) != c.card {
			t.Errorf("%+v: wrong questions", c.parts)
		}
		if strings.Contains(sys, "\n- type, in logos: ") != c.logo || strings.Contains(schema, `"media_outlet","person_public","other"],"type":"string"`) != c.logo {
			t.Errorf("%+v: a logo's type asked for wrongly", c.parts)
		}
		if !strings.Contains(sys, "\n\nAnswer only with the JSON object") {
			t.Errorf("%+v: the end of the instructions is missing", c.parts)
		}
		if SchemaOf(c.parts.PromptVersion()) != c.parts.SchemaVersion() {
			t.Errorf("%+v: schema version %s", c.parts, SchemaOf(c.parts.PromptVersion()))
		}
		versions[c.parts.PromptVersion()+c.parts.SchemaVersion()] = true
	}
	if len(versions) != 6 || (MediaParts{}).PromptVersion() != PromptVersion || (MediaParts{}).SchemaVersion() != SchemaVersion {
		t.Errorf("versions %v", versions)
	}
}

func TestScreenshot(t *testing.T) {
	num := func(p *float64) any {
		if p == nil {
			return nil
		}
		return *p
	}
	for name, c := range map[string]struct {
		ocr   string
		entry map[string]any
		// down, up, ping, amount: nil when dropped.
		want    [4]any
		dropped []string
	}{
		"speed test": {"DOWNLOAD Mbps 87.42 UPLOAD 12,5 PING 31 ms", map[string]any{"kind": "speed_test", "down": "87.42", "up": "12,5", "ping": "31", "unit": "mbps"},
			[4]any{87.42, 12.5, 31.0, nil}, nil},
		"arabic digits, kilobits": {"التحميل ٥١٢ كيلوبت", map[string]any{"kind": "speed_test", "down": "512", "unit": "kbps"},
			[4]any{0.512, nil, nil, nil}, nil},
		"an invented speed": {"DOWNLOAD 8.4", map[string]any{"kind": "speed_test", "down": "84", "unit": "mbps"},
			[4]any{}, []string{"speed"}},
		"no unit": {"DOWNLOAD 8.4", map[string]any{"kind": "speed_test", "down": "8.4", "unit": "none"},
			[4]any{}, []string{"speed"}},
		"too fast to be true": {"95 Gbps", map[string]any{"kind": "speed_test", "down": "95", "unit": "gbps"},
			[4]any{}, []string{"speed"}},
		"a part of a longer number": {"ID 12345 PING 7", map[string]any{"kind": "speed_test", "ping": "45"},
			[4]any{}, []string{"ping"}},
		"amount with thousands": {"فشل الدفع 25,000 د.ع", map[string]any{"kind": "failed_payment", "amount": "25000", "currency": "IQD"},
			[4]any{nil, nil, nil, 25000.0}, nil},
		"amount with a point for thousands": {"Failed: 25.000 IQD", map[string]any{"kind": "failed_payment", "amount": "25.000 IQD", "currency": "iqd"},
			[4]any{nil, nil, nil, 25000.0}, nil},
		"amount with spaces": {"Failed: 1 250 000 IQD", map[string]any{"kind": "failed_payment", "amount": "1 250 000 IQD", "currency": "IQD"},
			[4]any{nil, nil, nil, 1250000.0}, nil},
		"amount with cents": {"Declined $1,250.50", map[string]any{"kind": "failed_payment", "amount": "$1,250.50", "currency": "USD"},
			[4]any{nil, nil, nil, 1250.5}, nil},
		"dinars with three decimals": {"Declined 12.500 KWD", map[string]any{"kind": "failed_payment", "amount": "12.500", "currency": "KWD"},
			[4]any{nil, nil, nil, 12.5}, nil},
		"thousands of dollars": {"Declined 1.250.000 USD", map[string]any{"kind": "failed_payment", "amount": "1.250.000", "currency": "USD"},
			[4]any{nil, nil, nil, 1250000.0}, nil},
		"an account number in groups": {"Account 770 123 456", map[string]any{"kind": "failed_payment", "amount": "770 123 456", "currency": "IQD"},
			[4]any{}, []string{"amount"}},
		"an account number as the amount": {"Account 7701234567", map[string]any{"kind": "failed_payment", "amount": "7701234567", "currency": "IQD"},
			[4]any{}, []string{"amount"}},
		"values of another kind": {"Error 500", map[string]any{"kind": "app_error", "down": "500", "unit": "mbps", "amount": "500", "currency": "USD"},
			[4]any{}, nil},
	} {
		r, dropped := parse(t, c.ocr, "shot", c.entry)
		s := r.Screenshot
		if s == nil {
			t.Errorf("%s: dropped", name)
			continue
		}
		if got := [4]any{num(s.DownloadMbps), num(s.UploadMbps), num(s.PingMS), num(s.Amount)}; got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
		if !slices.Equal(dropped, c.dropped) {
			t.Errorf("%s: dropped %v, want %v", name, dropped, c.dropped)
		}
		if (s.Currency != "") != (s.Amount != nil) {
			t.Errorf("%s: currency %q", name, s.Currency)
		}
	}
}

// No customer's number in the error, a company linked to the registry, and
// never a person in its place.
func TestScreenshotKeepsNoPersonalData(t *testing.T) {
	r, _ := parse(t, "", "shot", map[string]any{"kind": "app_error", "name": "آسياسيل", "conf": 90,
		"error": "ERR-42: 0770 123 4567, card 4111-1111-1111-1111, ref ٩٩٩٩٩٩٩٩٩٩٩٩, a@b.iq failed"})
	s := r.Screenshot
	if s.EntityID != "asiacell" || s.EntityName != "Asiacell" || s.Confidence != 0.9 {
		t.Errorf("company %q %q, confidence %v", s.EntityID, s.EntityName, s.Confidence)
	}
	if longDigits.MatchString(s.ErrorText) || strings.Contains(s.ErrorText, "@") || !strings.HasPrefix(s.ErrorText, "ERR-42: ") || !strings.HasSuffix(s.ErrorText, " failed") {
		t.Errorf("error %q", s.ErrorText)
	}
	r, _ = parse(t, "", "shot", map[string]any{"kind": "support_chat", "name": "Someone Private"})
	if s := r.Screenshot; s == nil || s.EntityID != "" || s.EntityName != "" {
		t.Errorf("a person kept as the company: %+v", s)
	}
	if r, dropped := parse(t, "", "shot", map[string]any{"kind": "selfie"}); r.Screenshot != nil || !slices.Equal(dropped, []string{"screenshot"}) {
		t.Errorf("an unknown kind kept: %+v", r.Screenshot)
	}
}

func TestNewsCard(t *testing.T) {
	const ocr = "وكالة المثال\nالوزير: افتتاح ثلاثة جسور جديدة في بغداد قبل نهاية السنة\n٢٢ كانون الأول ٢٠٢٦"
	entry := func(kv ...string) map[string]any {
		m := map[string]any{"kind": "quote", "page": "وكالة المثال", "id": "", "speaker": "الوزير", "date": "2026-12-22", "conf": 80,
			"text": "افتتاح ثلاثة جسور جديدة في بغداد قبل نهاية السنة"}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	r, dropped := parse(t, ocr, "card", entry())
	want := core.NewsCard{Kind: core.CardQuote, ClaimedID: "outlet", ClaimedName: "وكالة المثال", SpeakerID: "minister", SpeakerName: "The Minister",
		Headline: "افتتاح ثلاثة جسور جديدة في بغداد قبل نهاية السنة", PrintedDate: "2026-12-22", Confidence: 0.8}
	if r.NewsCard == nil || *r.NewsCard != want || len(dropped) > 0 {
		t.Fatalf("card %+v, dropped %v", r.NewsCard, dropped)
	}
	// The page's name only as a logo: the registry's name.
	if r, _ := parse(t, ocr, "card", entry("page", "", "id", "outlet")); r.NewsCard.ClaimedID != "outlet" || r.NewsCard.ClaimedName != "Example News" {
		t.Errorf("logo only: %+v", r.NewsCard)
	}
	// A year the card doesn't show, and a date that can't be.
	for _, d := range []string{"2025-12-22", "2026-12-23", "2026-13-22", "22/12/2026"} {
		if r, dropped := parse(t, ocr, "card", entry("date", d)); r.NewsCard.PrintedDate != "" || !slices.Equal(dropped, []string{"date"}) {
			t.Errorf("date %s kept", d)
		}
	}
	// Another headline than the one in the image (a translation, say).
	if r, dropped := parse(t, ocr, "card", entry("text", "Three new bridges open in Baghdad")); r.NewsCard != nil || !slices.Equal(dropped, []string{"news_card"}) {
		t.Errorf("a headline that isn't in the image kept: %+v", r.NewsCard)
	}
	// A speaker only when the registry or the model says public person.
	person := func(typ string) map[string]any {
		return map[string]any{"name": "علي حسن", "type": typ, "sent": "neutral"}
	}
	if r, _ := parse(t, ocr, "card", entry("speaker", "علي حسن"), person("person_public")); r.NewsCard.SpeakerName != "علي حسن" {
		t.Errorf("a public person's name dropped: %+v", r.NewsCard)
	}
	for _, s := range []string{"علي حسن", "Someone Private"} {
		if r, dropped := parse(t, ocr, "card", entry("speaker", s), person("person_private")); r.NewsCard.SpeakerName != "" || !slices.Equal(dropped, []string{"speaker"}) {
			t.Errorf("a private person kept: %+v", r.NewsCard)
		}
	}
}
