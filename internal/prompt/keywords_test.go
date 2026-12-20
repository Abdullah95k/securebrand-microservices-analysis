package prompt

import (
	"encoding/json"
	"strings"
	"testing"

	contracts "github.com/abdullah95k/securebrand-contracts"
)

// TestParseKeywords: variants get the keyword's group in their ID and the
// script of their spelling; a spelling that folds to the keyword or to an
// earlier variant, an unknown kind or language, an empty or overlong
// spelling, an unknown keyword and a repeated keyword are dropped; the
// most confident are kept up to the cap; a keyword left out of the answer
// is missing from the result, one answered with none is present.
func TestParseKeywords(t *testing.T) {
	in := []KeywordInput{
		{ID: "k1", Keyword: "بغداد", Language: "ar", Group: "baghdad"},
		{ID: "k2", Keyword: "Zain", Language: "en", Group: "zain"},
		{ID: "k3", Keyword: "اسيا سيل", Language: "ar", Group: "اسيا سيل"},
	}
	raw := "```json\n" + `{"keywords":[
		{"id":"k1","variants":[
			{"spelling":"بَغْداد","language":"ar","kind":"misspelling","ambiguous":false,"confidence":50},
			{"spelling":"  baghdad ","language":"ar","kind":"arabizi","ambiguous":false,"confidence":60},
			{"spelling":"Baghdad","language":"en","kind":"other","ambiguous":false,"confidence":95},
			{"spelling":"#بغداد","language":"ar","kind":"hashtag","ambiguous":false,"confidence":90},
			{"spelling":"بەغدا","language":"ckb","kind":"kurdish","ambiguous":false,"confidence":0.8},
			{"spelling":"بغدادي","language":"ar","kind":"slang","ambiguous":false,"confidence":70},
			{"spelling":"بغدات","language":"xx","kind":"misspelling","ambiguous":false,"confidence":70},
			{"spelling":"   ","language":"ar","kind":"dialect","ambiguous":false,"confidence":70},
			{"spelling":"#","language":"ar","kind":"hashtag","ambiguous":false,"confidence":70},
			{"spelling":"` + strings.Repeat("ب", MaxSpellingRunes+1) + `","language":"ar","kind":"dialect","ambiguous":false,"confidence":70},
			{"spelling":"بغدات","language":"ar","kind":"misspelling","ambiguous":true,"confidence":140},
			{"spelling":"bexda","language":"ar","kind":"arabizi","ambiguous":false,"confidence":85},
			{"spelling":"بغداديه","language":"ar-Latn","kind":"dialect","ambiguous":false,"confidence":10},
			{"spelling":"Bağdat","language":"tr","kind":"other","ambiguous":false,"confidence":90}
		]},
		{"id":"k1","variants":[{"spelling":"x","language":"en","kind":"other","ambiguous":false,"confidence":90}]},
		{"id":"k9","variants":[{"spelling":"y","language":"en","kind":"other","ambiguous":false,"confidence":90}]},
		{"id":"k2","variants":[]}
	]}` + "\n```"
	got, err := ParseKeywords(raw, in, 5)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["k3"]; ok || len(got) != 2 {
		t.Fatalf("keywords %v, want k1 and k2 only", got)
	}
	if vs, ok := got["k2"]; !ok || len(vs) != 0 {
		t.Fatalf("k2: %v, want present with no variants", vs)
	}
	var spellings []string
	for _, v := range got["k1"] {
		spellings = append(spellings, v.Spelling)
	}
	// Folded "baghdad" twice: the more confident (other, 95) is kept; the
	// cap of 5 drops the least confident; Turkmen isn't a variant language.
	if want := "بغدات,Baghdad,#بغداد,bexda,بەغدا"; strings.Join(spellings, ",") != want {
		t.Fatalf("k1 variants %v, want %s", spellings, want)
	}
	v := got["k1"]
	if v[0].ID != contracts.KeywordID("baghdad", "ar", "بغدات") || v[0].Confidence != 1 || !v[0].Ambiguous || v[0].Script != "arabic" {
		t.Fatalf("first variant %+v", v[0])
	}
	if v[1].ID != "baghdad:en:baghdad" || v[1].Script != "latin" || v[1].Kind != "other" || v[1].Confidence != 0.95 {
		t.Fatalf("second variant %+v", v[1])
	}
	// Arabic in Latin letters is Arabizi, whatever language the model gave.
	if v[3].Language != "ar-Latn" || v[3].ID != "baghdad:ar-latn:bexda" || v[3].Script != "latin" {
		t.Fatalf("arabizi %+v", v[3])
	}
	if v[4].Language != "ckb" || v[4].Confidence != 0.8 {
		t.Fatalf("fraction confidence %+v", v[4])
	}
	if !contracts.ValidKeywordID(v[3].ID) || !contracts.ValidKeywordID(v[0].ID) {
		t.Fatalf("IDs not in KeywordID's form: %s %s", v[3].ID, v[0].ID)
	}
	if _, err := ParseKeywords("no json", in, 4); err == nil {
		t.Fatal("an answer with no JSON was accepted")
	}
}

// TestKeywordsPrompt: the group is shown only when it says more than the
// keyword; the schema asks for the closed lists; the user text carries the
// cap.
func TestKeywordsPrompt(t *testing.T) {
	u := KeywordsUser([]KeywordInput{
		{ID: "k1", Keyword: "بغداد", Language: "ar", Group: "baghdad"},
		{ID: "k2", Keyword: "Zain", Language: "en", Group: "zain"},
		{ID: "k3", Keyword: "Zain Iraq", Language: "en", Group: "zain-iraq"},
		{ID: "k4", Keyword: "اربيل", Language: "ckb", Group: contracts.KeywordGroup("اربيل")},
	}, 30)
	if !strings.Contains(u, "At most 30 variants") || !strings.Contains(u, `"group":"baghdad"`) || strings.Count(u, `"group"`) != 1 {
		t.Fatalf("user text: %s", u)
	}
	b, err := json.Marshal(KeywordsSchema())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"arabizi"`, `"hashtag"`, `"kmr"`, `"ambiguous":{"type":"boolean"}`, `"required":["spelling","language","kind","ambiguous","confidence"]`} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("schema lacks %s: %s", want, b)
		}
	}
	if Script("Bexda") != "latin" || Script("بغداد 2") != "arabic" || Script("#123") != "latin" {
		t.Fatal("script")
	}
}
