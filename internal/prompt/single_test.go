package prompt

import (
	"slices"
	"strings"
	"testing"
)

func TestSingle(t *testing.T) {
	tx := tax(t)
	sys := TextSystem(tx, Form{})
	for _, c := range singleChanges {
		if n := strings.Count(sys, c[0]); n != 1 {
			t.Errorf("%d times in the instructions: %q", n, c[0])
		}
	}
	got := SingleSystem(sys)
	for _, no := range []string{"Signals:", "sarcasm flag", "at most one:"} {
		if strings.Contains(got, no) {
			t.Errorf("%q is still there", no)
		}
	}

	for _, keywords := range []bool{false, true} {
		doc, _ := decode(t, SingleSchema(TextSchema(tx, keywords, Form{IDs: TopicIDsTopics})))
		item := doc["properties"].(map[string]any)["items"].(map[string]any)["items"].(map[string]any)
		props, required := item["properties"].(map[string]any), item["required"].([]any)
		if len(props) != len(required) || len(props) != len(ItemFields)+len(SignalFlags)+1+map[bool]int{true: 1}[keywords] {
			t.Errorf("%d fields, %d required", len(props), len(required))
		}
		for _, f := range append(slices.Clone(SignalFlags), "ad") {
			if !slices.Contains(required, any(f)) {
				t.Errorf("%q needn't be answered", f)
			}
		}
		if n := len(props["flags"].(map[string]any)["items"].(map[string]any)["enum"].([]any)); n != len(LegalFlags) {
			t.Errorf("%d flags", n)
		}
	}
	// Production's own schema stays as it is.
	doc, _ := decode(t, TextSchema(tx, false, Form{IDs: TopicIDsTopics}))
	item := doc["properties"].(map[string]any)["items"].(map[string]any)["items"].(map[string]any)
	if len(item["required"].([]any)) != len(ItemFields) {
		t.Error("the schema of production changed")
	}
}

func TestFromSingle(t *testing.T) {
	answer := "```json\n" + `{"items":[
		{"i":0,"lng":"ar-iq","sent":"neutral","score":0,"conf":80,"topics":[],"intent":"spam_ad","emotion":"none","tox":"none",
		 "cs":false,"sarcasm":false,"spam":true,"hate":false,"threat":false,"harass":true,"urgent":false,"ad":"ad_sale","flags":["counterfeit"],"ppl":0},
		{"i":1,"lng":"ar-iq","sent":"negative","score":-50,"conf":80,"topics":[],"intent":"complaint","emotion":"anger","tox":"severe",
		 "cs":true,"sarcasm":true,"spam":false,"hate":true,"threat":true,"harass":false,"urgent":true,"ad":"none","flags":[],"ppl":0},
		null]}` + "\n```"
	got, missing, _, err := ParseText(FromSingle(answer), []int{0, 1}, tax(t), reg())
	if err != nil || len(missing) != 0 {
		t.Fatal(missing, err)
	}
	a, b := got[0], got[1]
	if !a.Spam || !a.Harassment || a.AdType != "sale" || !slices.Equal(a.Legal, []string{"counterfeit"}) || a.CodeSwitch || a.Sarcasm || a.Hate || a.Threat || a.Urgent {
		t.Errorf("first: %+v", a)
	}
	if b.Spam || b.Harassment || b.AdType != "" || !b.CodeSwitch || !b.Sarcasm || !b.Hate || !b.Threat || !b.Urgent {
		t.Errorf("second: %+v", b)
	}
	for _, s := range []string{"", "I think that", `{"items":7}`} {
		if FromSingle(s) != s {
			t.Errorf("%q became %q", s, FromSingle(s))
		}
	}
}
