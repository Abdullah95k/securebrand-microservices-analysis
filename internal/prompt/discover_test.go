package prompt

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestParseDiscover: an unknown group becomes the term's own; a relevance
// above 1 is a percentage, and is clamped; the language comes from the
// closed list, else from the script, and Arabizi is told apart by the
// script; a decision other than accept or reject, an unknown id and a
// second answer for one id are left out; the reason is cut.
func TestParseDiscover(t *testing.T) {
	in := []DiscoverInput{
		{ID: "t1", Term: "#زين_كاش", Group: "zain-iraq"},
		{ID: "t2", Term: "zain cash", Group: "zain-iraq"},
		{ID: "t3", Term: "مبروك", Group: "zain-iraq"},
		{ID: "t4", Term: "اسياسيل كاش", Group: "zain-iraq"},
		{ID: "t5", Term: "x", Group: "zain-iraq"},
	}
	raw := `Here: {"terms": [
		{"id": "t1", "decision": "accept", "group": "zain-iraq", "relevance": 0.9, "generic": false, "spam": false, "unsafe": false, "ambiguous": false, "language": "ar", "reason": "Zain's wallet"},
		{"id": "t1", "decision": "reject", "group": "zain-iraq", "relevance": 0, "language": "ar", "reason": "again"},
		{"id": "t2", "decision": "ACCEPT", "group": "nowhere", "relevance": 85, "language": "ar", "reason": "` + strings.Repeat("long ", 80) + `"},
		{"id": "t3", "decision": "reject", "group": "zain-iraq", "relevance": 1.7, "generic": true, "language": "xx", "reason": "a common word"},
		{"id": "t4", "decision": "accept", "group": "asiacell", "relevance": -1, "language": "ar-Latn", "reason": "Asiacell's"},
		{"id": "t5", "decision": "maybe", "group": "zain-iraq", "relevance": 0.5, "language": "en", "reason": ""},
		{"id": "t9", "decision": "accept", "group": "zain-iraq", "relevance": 0.5, "language": "en", "reason": ""}
	]}`
	got, err := ParseDiscover(raw, in, []string{"zain-iraq", "asiacell"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("%d answers: %+v", len(got), got)
	}
	if d := got["t1"]; !d.Accept || d.Group != "zain-iraq" || d.Relevance != 0.9 || d.Language != "ar" || d.Script != "arabic" {
		t.Errorf("t1 %+v", d)
	}
	if d := got["t2"]; !d.Accept || d.Group != "zain-iraq" || d.Relevance != 0.85 || d.Language != "ar-Latn" || d.Script != "latin" ||
		len([]rune(d.Reason)) != MaxReasonRunes {
		t.Errorf("t2 %+v", d)
	}
	if d := got["t3"]; d.Accept || !d.Generic || d.Relevance != 0.017 || d.Language != "ar" {
		t.Errorf("t3 %+v", d)
	}
	if d := got["t4"]; !d.Accept || d.Group != "asiacell" || d.Relevance != 0 || d.Language != "ar" {
		t.Errorf("t4 %+v", d)
	}
	if _, err := ParseDiscover("no json", in, nil); err == nil {
		t.Error("no JSON accepted")
	}
}

// TestDiscoverPrompt: the groups and terms are JSON in their own tags,
// with a group's keywords capped and an entity term's entity; the schema
// is valid JSON and asks for every field.
func TestDiscoverPrompt(t *testing.T) {
	kws := make([]string, 20)
	for i := range kws {
		kws[i] = "k" + string(rune('a'+i))
	}
	u := DiscoverUser([]DiscoverGroup{{ID: "zain-iraq", Name: "Zain Iraq", Type: "brand", Keywords: kws}, {ID: "asiacell"}},
		[]DiscoverInput{{ID: "t1", Term: "#زين_كاش", Kind: "hashtag", Group: "zain-iraq", Items: 30, Authors: 8, Sources: 4, Trend: 2.345,
			Extracts: []string{"زين #زين_كاش [phone]"}}, {ID: "t2", Term: "Fastlink", Kind: "entity", Group: "zain-iraq", Entity: "Fastlink", Type: "brand"}})
	gs := between(t, u, "groups")
	ts := between(t, u, "terms")
	var groups []struct {
		ID       string
		Keywords []string
	}
	var terms []struct {
		ID       string
		Accounts int
		Trend    float64
		Extracts []string
		Entity   *struct{ Name, Type string }
	}
	if err := json.Unmarshal([]byte(gs), &groups); err != nil || len(groups) != 2 || len(groups[0].Keywords) != MaxGroupKeywords ||
		groups[1].Keywords == nil {
		t.Fatalf("groups %s (%v)", gs, err)
	}
	if err := json.Unmarshal([]byte(ts), &terms); err != nil || len(terms) != 2 || terms[0].Accounts != 4 || terms[0].Trend != 2.3 ||
		terms[0].Entity != nil || terms[1].Entity == nil || terms[1].Entity.Type != "brand" || terms[1].Extracts == nil {
		t.Fatalf("terms %s (%v)", ts, err)
	}
	b, err := json.Marshal(DiscoverSchema())
	if err != nil || !strings.Contains(string(b), `"relevance"`) || !strings.Contains(string(b), `"unsafe"`) {
		t.Fatalf("schema %s (%v)", b, err)
	}
}

func between(t *testing.T, s, tag string) string {
	t.Helper()
	start, end := strings.Index(s, "<"+tag+">"), strings.Index(s, "</"+tag+">")
	if start < 0 || end < start {
		t.Fatalf("no <%s> in %q", tag, s)
	}
	return strings.TrimSpace(s[start+len(tag)+2 : end])
}
