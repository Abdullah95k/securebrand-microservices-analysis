package prompt

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// A request that only perceives has no topic list and no question about what
// the file means, and a version of its own, with every optional question.
func TestPerceiveRequest(t *testing.T) {
	versions := map[string]bool{}
	for _, parts := range []MediaParts{{}, {Screenshots: true}, {NewsCards: true}, {LogoTypes: true}, {Screenshots: true, NewsCards: true, LogoTypes: true},
		{NameMoods: true}, {NameMoods: true, Screenshots: true}} {
		judged := parts
		parts.Perceive = true
		sys, old := MediaSystem(nil, parts), MediaSystem(tax(t), judged)
		if len(sys)*2 > len(old) {
			t.Errorf("%+v: %d letters of instructions, %d with the topic list", parts, len(sys), len(old))
		}
		for _, no := range []string{"TAXONOMY", "topics", "ad_own", "defamation"} {
			if strings.Contains(sys, no) {
				t.Errorf("%+v: the instructions say %q", parts, no)
			}
		}
		if !strings.Contains(sys, "1500 characters") || !strings.HasSuffix(sys, "\n\nAnswer only with the JSON object the schema requires.\n") {
			t.Errorf("%+v: instructions\n%s", parts, sys)
		}
		out, schema := decode(t, MediaSchema(nil, parts))
		props := out["properties"].(map[string]any)
		want := []string{"desc", "ents", "flags", "labels", "logos", "ocr", "people"}
		for _, x := range []struct {
			on         bool
			line, prop string
		}{{parts.Screenshots, "\n- shot: ", "shot"}, {parts.NewsCards, "\n- card: ", "card"}, {parts.LogoTypes, "\n- type, in logos: ", ""}, {parts.NameMoods, "\n- sent, score, aspect, in ents: ", ""}} {
			if strings.Contains(sys, x.line) != x.on {
				t.Errorf("%+v: %q is there: %v", parts, x.line, !x.on)
			}
			if x.on && x.prop != "" {
				want = append(want, x.prop)
			}
		}
		var got []string
		for k := range props {
			got = append(got, k)
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%+v: it asks for %v, want %v", parts, got, want)
		}
		flags, _ := json.Marshal(props["flags"])
		if strings.Contains(schema, `"sent"`) != parts.NameMoods || strings.Contains(schema, `"aspect"`) != parts.NameMoods || strings.Count(string(flags), `","`) != len(VisualFlags)-1 {
			t.Errorf("%+v: schema %s", parts, schema)
		}
		v := parts.PromptVersion()
		if !Perceived(v) || !Perceived(v+WithCover) || Perceived(judged.PromptVersion()) || Perceived(judged.PromptVersion()+WithCover) {
			t.Errorf("version %q isn't told from %q", v, judged.PromptVersion())
		}
		if SchemaOf(v) != parts.SchemaVersion() || SchemaOf(v+WithCover) != parts.SchemaVersion() {
			t.Errorf("%q has schema %q, want %q", v, SchemaOf(v), parts.SchemaVersion())
		}
		versions[v] = true
		if parts.Cover() != CoverSeen || judged.Cover() != CoverToo {
			t.Errorf("%+v: the cover is told of as %q", parts, parts.Cover())
		}
	}
	if len(versions) != 7 {
		t.Errorf("versions %v", versions)
	}
	for _, f := range VisualFlags {
		if !slices.Contains(LegalFlags, f) {
			t.Errorf("%s isn't among the legal flags", f)
		}
	}
}

// Whatever a model says beyond what is there is dropped: nobody asked it.
func TestParsePerceived(t *testing.T) {
	raw, err := json.Marshal(map[string]any{
		"logos": []any{map[string]any{"name": "Asiacell", "id": "asiacell", "conf": 90}},
		"ocr":   strings.Repeat("كلمة ", 400), "desc": strings.Repeat("A man waves. ", 100), "labels": []string{"man"}, "people": 1,
		"sent": "negative", "score": -80, "conf": 90, "topics": []string{"other"},
		"ents": []any{map[string]any{"name": "آسياسيل", "type": "brand", "id": "asiacell", "sent": "negative", "score": -50, "aspect": "price"},
			map[string]any{"name": "Erbil", "type": "place", "id": ""}},
		"flags": []string{"weapons", "ad_own", "defamation", "graphic_violence"},
	})
	if err != nil {
		t.Fatal(err)
	}
	r, p, err := ParsePerceived(string(raw), MediaParts{Perceive: true}.PromptVersion(), reg())
	if err != nil {
		t.Fatal(err)
	}
	if n := utf8.RuneCountInString(r.TextInImage); n < 1400 || n > maxSeenOCRRunes {
		t.Errorf("%d letters of writing", n)
	}
	if n := utf8.RuneCountInString(r.Description); n < 700 || n > maxSeenDescRunes {
		t.Errorf("a description of %d letters", n)
	}
	if r.Sentiment != "" || r.Score != 0 || r.Confidence != 0 || r.Topics != nil || r.AdType != "" {
		t.Errorf("judged: %+v", r)
	}
	if !slices.Equal(r.Legal, []string{"weapons", "graphic_violence"}) || p.FixedValues != 2 {
		t.Errorf("signs %v, %d values mended", r.Legal, p.FixedValues)
	}
	if len(r.Entities) != 2 || r.Entities[0].ID != "asiacell" || r.PeopleCount != 1 || len(r.Logos) != 1 {
		t.Fatalf("seen: %+v", r)
	}
	for _, e := range r.Entities {
		if e.Sentiment != "" || e.Score != 0 || e.Aspect != "" {
			t.Errorf("%s is judged: %+v", e.Name, e)
		}
	}
	// Asked for the mood toward each name, it is kept, and no other.
	r, _, err = ParsePerceived(string(raw), MediaParts{Perceive: true, NameMoods: true, NewsCards: true}.PromptVersion()+WithCover, reg())
	if err != nil || r.Sentiment != "" || r.Score != 0 || r.Topics != nil || r.AdType != "" || len(r.Legal) != 2 || len(r.Entities) != 2 {
		t.Fatalf("with the names' mood: %+v, %v", r, err)
	}
	if e := r.Entities[0]; e.Sentiment != "negative" || e.Score != -0.5 || e.Aspect != "price" {
		t.Errorf("a name's mood is lost: %+v", e)
	}
	// The same answer to today's request is read as ever.
	if r, _, err = ParseMedia(string(raw), tax(t), reg()); err != nil || r.Sentiment != "negative" || len(r.Topics) != 1 || r.AdType != "own" ||
		utf8.RuneCountInString(r.TextInImage) > maxOCRRunes || r.Entities[0].Sentiment != "negative" {
		t.Errorf("today's: %+v, %v", r, err)
	}
	if _, _, err := ParsePerceived("no", PromptVersion+perceived, reg()); err == nil {
		t.Error("no JSON, and no error")
	}
}

func TestAltText(t *testing.T) {
	for in, want := range map[string]string{
		"": "",
		"Photo by Somebody Private on January 02, 2027. May be an image of 2 people and text that says 'خصم 50'.": "May be an image of 2 people and text that says 'خصم 50'.",
		"Photo shared by Somebody on January 02, 2027 tagging @some.body. May be an image of @other_one, tea":     "May be an image of , tea",
		"Photo by Somebody Private on January 02, 2027.":                                                          "",
		"Video shared by Somebody": "",
		"قد تكون صورة لـ \u200fشخص واحد\u200f و\u200fنص\u200f": "قد تكون صورة لـ \u200fشخص واحد\u200f و\u200fنص\u200f",
		"صورة من فلان. قد تكون صورة لـ \u200fطعام\u200f":       "قد تكون صورة لـ \u200fطعام\u200f",
		"No photo description available.":                      "",
		"لا يتوفر وصف للصورة.":                                 "",
		"A plate of  rice\nand fish":                           "A plate of rice and fish",
	} {
		if got := AltText(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	if n := utf8.RuneCountInString(AltText("May be " + strings.Repeat("a ", 2000))); n == 0 || n > maxAltRunes+2 {
		t.Errorf("%d letters", n)
	}
}

func TestMediaFrom(t *testing.T) {
	for _, c := range []struct {
		about, page string
		comment     bool
		alt, want   string
	}{
		{"", "", false, "", ""},
		{"", "قناة\nالمثال", false, "", "page: قناة المثال"},
		{"", "قناة المثال", true, "", "page: قناة المثال (the image is in a comment there, not from the page itself)"},
		{"", "", true, "May be tea", "alt: May be tea"},
		{"A banner.", "P", false, "May be tea", "A banner.\npage: P\nalt: May be tea"},
	} {
		if got := MediaFrom(c.about, c.page, c.comment, c.alt); got != c.want {
			t.Errorf("%+v: %q", c, got)
		}
	}
}
