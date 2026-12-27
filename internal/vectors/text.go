package vectors

import (
	"regexp"
	"unicode"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

const (
	// pieceMost is how many letters one vector stands for at most: with more,
	// it says little of any of them. A longer text gets several.
	pieceMost = 1500
	// pieceLeast is where the search for the end of a sentence begins.
	pieceLeast = 900
)

// piece is a text, or a part of a long one.
type piece struct {
	n, of int // which piece, from 1, of how many
	// start and end are its place in the text, in code points; both 0 for a
	// whole text.
	start, end int
	text       string
}

// Handles are tagged accounts in a text.
var Handles = regexp.MustCompile(`@[\p{L}\p{M}\p{N}_.\-]+`)

// hasWords says whether a text has something to say apart from links and
// tagged accounts: two letters at least. One without gets no vector.
func hasWords(text string) bool {
	n := 0
	for _, r := range Handles.ReplaceAllString(textnorm.StripLinks(text), " ") {
		if unicode.IsLetter(r) {
			if n++; n == 2 {
				return true
			}
		}
	}
	return false
}

// pieces cuts a long text at the ends of sentences, else between words, into
// parts of at most pieceMost letters.
func pieces(text string) []piece {
	rs := []rune(text)
	for len(rs) > 0 && unicode.IsSpace(rs[len(rs)-1]) {
		rs = rs[:len(rs)-1]
	}
	var out []piece
	for start := 0; ; {
		for start < len(rs) && unicode.IsSpace(rs[start]) {
			start++
		}
		end := pieceEnd(rs, start)
		out = append(out, piece{n: len(out) + 1, start: start, end: end, text: string(rs[start:end])})
		if start = end; start >= len(rs) {
			break
		}
	}
	if len(out) == 1 {
		return []piece{{n: 1, of: 1, text: out[0].text}}
	}
	for i := range out {
		out[i].of = len(out)
	}
	return out
}

// pieceEnd is where the piece that begins at start ends.
func pieceEnd(rs []rune, start int) int {
	rest := len(rs) - start
	if rest <= pieceMost {
		return len(rs)
	}
	most, least := start+pieceMost, start+pieceLeast
	if rest < pieceMost+pieceMost/5 { // no short remainder: two halves
		most, least = start+rest*3/5, start+rest*2/5
	}
	space := 0
	for i := most; i > least; i-- { // a piece ends before rs[i]
		switch last := rs[i-1]; {
		case last == '\n', unicode.IsSpace(rs[i]) && isStop(last):
			return i
		case space == 0 && unicode.IsSpace(rs[i]):
			space = i
		}
	}
	if space > 0 {
		return space
	}
	return most
}

// isStop reports the marks that end a sentence, in Arabic and Kurdish too.
func isStop(r rune) bool {
	switch r {
	case '.', '!', '?', '؟', '۔', '…', '؛', ';':
		return true
	}
	return false
}
