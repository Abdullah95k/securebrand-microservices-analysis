package taxonomy

import (
	"strings"
	"testing"
)

func TestDefaultTaxonomy(t *testing.T) {
	tx, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if tx.Version != "tax-v1" || tx.Len() < 100 || !tx.Valid("telecom.network") || !tx.Valid("other") || tx.Valid("telecom") == false {
		t.Fatalf("taxonomy %s with %d topics", tx.Version, tx.Len())
	}
	if tx.Valid("telecom.nope") {
		t.Fatal("unknown topic valid")
	}
	if !strings.Contains(tx.Prompt(), "  telecom.network: Network coverage and call quality / ") {
		t.Fatal("prompt rendering")
	}
	if len(tx.IDs()) != tx.Len() {
		t.Fatal("ids")
	}
}

// TestShortPrompt: a name stays only where it says more than the ID, and the
// IDs and their places stay as they are.
func TestShortPrompt(t *testing.T) {
	tx, err := Parse([]byte(`version: v
topics:
  - {id: services, en: Public services, ar: خدمات, children: [
      {id: services.power_cuts, en: Power Cuts, ar: انقطاع الكهرباء},
      {id: services.roads, en: Roads, ar: الطرق والجسور والمرور},
      {id: services.ration_card, en: Ration Card Reform, ar: البطاقة التموينية}]}
  - {id: other, en: Other, ar: أخرى}`))
	if err != nil {
		t.Fatal(err)
	}
	want := `services: Public services
  services.power_cuts
  services.roads / الطرق والجسور والمرور
  services.ration_card: Ration Card Reform / البطاقة التموينية
other
`
	if got := tx.ShortPrompt(); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if n := tx.KeepArabic(); n != 2 {
		t.Errorf("%d topics keep the Arabic name, want 2", n)
	}
	full, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	short := full.ShortPrompt()
	if a, b := strings.Count(full.Prompt(), "\n"), strings.Count(short, "\n"); a != b || b != full.Len() {
		t.Errorf("%d lines, %d in the short list, %d topics", a, b, full.Len())
	}
	if 10*len(short) > 7*len(full.Prompt()) {
		t.Errorf("the short list has %d bytes of %d", len(short), len(full.Prompt()))
	}
}

func TestParseRejects(t *testing.T) {
	for name, doc := range map[string]string{
		"no version":   "topics: [{id: a}]",
		"no topics":    "version: v",
		"duplicate":    "version: v\ntopics: [{id: a}, {id: a}]",
		"bad child":    "version: v\ntopics: [{id: a, children: [{id: b.c}]}]",
		"empty id":     "version: v\ntopics: [{id: ''}]",
		"invalid yaml": "version: [",
	} {
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := Load("/nonexistent.yaml"); err == nil {
		t.Fatal("missing file accepted")
	}
}
