package prompt

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// TestWhole: what a post as a whole is about is asked with the text routes' own
// rules, without a word on names and the other answers that aren't wanted.
func TestWhole(t *testing.T) {
	// Every line and part taken out is still one of the instructions.
	for _, s := range []string{"\nSENTIMENT\n", "\nTOPICS AND SIGNALS\n", "\nTAXONOMY", "\n- new_topics: ", "\n- tox: ", "\n  - cs: ",
		` and nothing is proposed. kw (only when the schema asks for it): up to 5 short keywords in the item's language.`} {
		if n := strings.Count(textInstructions, s); n != 1 {
			t.Errorf("%d times in the instructions: %q", n, s)
		}
	}
	f := Form{IDs: TopicIDsTopics, PostMedia: true, Whole: true}
	if p, s := f.PromptVersion(), f.SchemaVersion(); p != PromptVersion+"+pmedia+whole" || s != SchemaVersion+"+whole" {
		t.Errorf("recorded as %s/%s", p, s)
	}
	parts := MediaParts{Whole: true}
	if SchemaOf(parts.PromptVersion()) != parts.SchemaVersion() {
		t.Errorf("schema version %s", SchemaOf(parts.PromptVersion()))
	}
	text, media := TextSystem(tax(t), f), MediaSystem(tax(t), parts)
	for name, sys := range map[string]string{"text": text, "media": media} {
		for _, want := range []string{"\nSENTIMENT\n", "\nTOPICS AND SIGNALS\n", "- intent", "- emotion", tax(t).Prompt()} {
			if !strings.Contains(sys, want) {
				t.Errorf("%s: no %q", name, want)
			}
		}
		for _, no := range []string{"- new_topics: ", "- tox: ", "  - cs: ", "kw ("} {
			if strings.Contains(sys, no) {
				t.Errorf("%s: says %q", name, no)
			}
		}
	}
	if strings.Contains(text, "\nENTITIES") || !strings.Contains(text, shownHead) {
		t.Error("the request asks for names, or doesn't say what shows is")
	}
	if !strings.HasPrefix(media, strings.TrimSuffix(MediaSystem(tax(t), MediaParts{}), mediaEnd+tax(t).Prompt())) {
		t.Error("the picture's own questions changed")
	}

	_, raw := decode(t, TextSchema(tax(t), true, f))
	for _, no := range []string{`"ents"`, `"lng"`, `"kw"`, `"tox"`, `"ppl"`, `"new_topics"`, `"cs"`} {
		if strings.Contains(raw, no) {
			t.Errorf("asked for %s", no)
		}
	}
	_, raw = decode(t, MediaSchema(tax(t), parts))
	if _, before := decode(t, MediaSchema(tax(t), MediaParts{})); !strings.Contains(raw, `"post":{`) || strings.Contains(before, `"post":{`) ||
		strings.Count(raw, `"politics.parliament"`) != strings.Count(before, `"politics.parliament"`) {
		t.Error("the post isn't asked about, or the topics stand there twice")
	}
}

func TestParseWhole(t *testing.T) {
	r, p, err := ParseWhole(`{"ocr":"x","sent":"neutral","post":{"sent":"negative","score":-60,"conf":90,"topics":["politics.parliament","no.such"],
		"intent":"complaint","emotion":"anger","flags":["sarcasm"]}}`, tax(t))
	if err != nil || r.Sentiment != "negative" || r.Score != -0.6 || !slices.Equal(r.Topics, []string{"politics.parliament"}) || r.Intent != "complaint" ||
		r.Emotion != "anger" || !r.Sarcasm || len(r.Entities) != 0 || p.InvalidTopics != 1 {
		t.Errorf("%+v, %+v, %v", r, p, err)
	}
	for _, raw := range []string{"no", `{"ocr":"x"}`, `{"post":{"sent":"fine"}}`, `{"post":{}}`} {
		if _, _, err := ParseWhole(raw, tax(t)); !errors.Is(err, ErrInvalidJSON) {
			t.Errorf("%s: %v", raw, err)
		}
	}
}
