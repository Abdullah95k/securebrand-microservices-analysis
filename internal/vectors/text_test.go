package vectors

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestHasWords(t *testing.T) {
	for text, want := range map[string]bool{
		"": false, "❤️❤️": false, "!!! 100": false, "و": false, "لا": true, "ok": true,
		"@ali_99 @سارة": false, "@ali_99 شوف": true, "https://example.com/abc": false, "https://example.com/abc شوف": true,
	} {
		if hasWords(text) != want {
			t.Errorf("%q: has words %v", text, !want)
		}
	}
}

func TestPieces(t *testing.T) {
	for _, text := range []string{"قصير", "  with spaces around \n", strings.Repeat("a", pieceMost)} {
		ps := pieces(text)
		if len(ps) != 1 || ps[0] != (piece{n: 1, of: 1, text: strings.TrimSpace(text)}) {
			t.Errorf("a short text: %+v", ps)
		}
	}
	sentence := "هذا سطر طويل من نص منطوق يتكرر هنا كثيرا جدا. "
	for name, x := range map[string]struct {
		text   string
		pieces int
		stops  bool
	}{
		"sentences":            {strings.Repeat(sentence, 100), 4, true},
		"a little over":        {strings.Repeat(sentence, 34), 2, true},
		"no sentence ends":     {strings.Repeat("كلمة ", 1000), 4, false},
		"no spaces, one block": {strings.Repeat("ه", 4000), 3, false},
	} {
		ps := pieces(x.text)
		if len(ps) != x.pieces {
			t.Errorf("%s: %d pieces, want %d", name, len(ps), x.pieces)
		}
		rs := []rune(x.text)
		letters := 0
		for i, p := range ps {
			n := utf8.RuneCountInString(p.text)
			letters += n
			if n > pieceMost || n < 200 || p.n != i+1 || p.of != len(ps) || p.text != string(rs[p.start:p.end]) {
				t.Errorf("%s: piece %d of %d, %d letters, at %d to %d", name, p.n, p.of, n, p.start, p.end)
			}
			if x.stops && !strings.HasSuffix(p.text, ".") {
				t.Errorf("%s: piece %d ends within a sentence", name, p.n)
			}
		}
		if spaces := len(ps) - 1; letters < len(strings.TrimSpace(x.text))/2-spaces && letters < utf8.RuneCountInString(strings.TrimSpace(x.text))-spaces {
			t.Errorf("%s: %d letters in the pieces", name, letters)
		}
	}
}
