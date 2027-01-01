package prompt

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
)

func TestTopicsAlone(t *testing.T) {
	tax, err := taxonomy.New("t", []taxonomy.Topic{
		{ID: "services", EN: "Services", AR: "خدمات", Children: []taxonomy.Topic{{ID: "services.power", EN: "Power", AR: "كهرباء"}}},
		{ID: "other", EN: "Other", AR: "أخرى"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// What is asked about topics is what the whole reading asks.
	for _, s := range []string{
		`every taxonomy id below that the item is about, said directly or only implied (slang, complaints, jokes): "الوطنية طافية من الصبح" and "امبيرات المولدة غالية" are about electricity supply even without the word electricity. Most items have one to three; at most 10; most specific first; "other" only if nothing fits`,
		`Content is mostly Iraqi Arabic dialect (comments) and Modern Standard Arabic (news posts), also Arabizi`,
		`"your network", "شبكتكم", "انتم" refer to the page's brand.`, tax.Prompt(),
	} {
		if !strings.Contains(TopicsSystem(tax), s) || !strings.Contains(TextSystem(tax, Form{}), s) {
			t.Errorf("both don't say %q", s)
		}
	}
	for ids, want := range map[bool]bool{true: true, false: false} {
		b, err := json.Marshal(TopicsSchema(tax, ids))
		if err != nil || strings.Contains(string(b), "services.power") != want {
			t.Errorf("ids %v: %s, %v", ids, b, err)
		}
	}
	if got, want := TopicsUser([]TopicsItem{{I: 1, Kind: "comment", Post: "p", Text: "x"}}), "<items>\n"+`[{"i":1,"kind":"comment","post":"p","text":"x"}]`+"\n</items>"; got != want {
		t.Errorf("%s", got)
	}

	got, wrong, err := ParseTopics("```json\n"+`{"items":[{"i":2,"topics":["services.power","gone","services.power"]},{"i":1,"topics":[]},{"i":2,"topics":["other"]},
		{"i":3,"topics":["gone"]},{"i":9,"topics":["other"]},{"topics":["other"]}]}`+"\n```", 4, tax)
	want := map[int][]string{1: nil, 2: {"services.power"}}
	if err != nil || wrong != 2 || !maps.EqualFunc(got, want, slices.Equal) {
		t.Errorf("%v, %d, %v", got, wrong, err)
	}
	for _, raw := range []string{"", "no", `{"items":"x"}`, `{}`} {
		if _, _, err := ParseTopics(raw, 1, tax); err == nil {
			t.Errorf("%q: no error", raw)
		}
	}
}
