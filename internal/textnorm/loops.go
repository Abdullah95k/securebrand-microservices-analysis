package textnorm

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// A speech model that loses the thread writes one thing over and over: a
// phrase, or one letter hundreds of times inside a word.
const (
	loopPhrase  = 30 // words in the longest phrase looked for
	loopGroup   = 4  // letters in the longest group looked for in a word
	loopLetters = 10 // a group more often than this in a row is a loop...
	loopKeep    = 3  // ...and this many of it stay
)

// CutLoops cuts what a speech model repeats: a phrase that comes more than
// limit times in a row is kept limit times, followed by "…", and a letter
// or group of letters that comes more than ten times in a row inside a word
// is kept three times. Words are compared as Normalize writes them. It also
// returns how many characters shorter the text is. A limit of 0 cuts nothing.
func CutLoops(s string, limit int) (string, int) {
	if limit <= 0 {
		return s, 0
	}
	out := CutLetterLoops(s)
	// Cutting a loop inside a longer one makes the longer one visible.
	for range 3 {
		next := cutPhrases(out, limit)
		if next == out {
			break
		}
		out = next
	}
	return out, max(0, utf8.RuneCountInString(s)-utf8.RuneCountInString(out))
}

// CutLetterLoops cuts only the letters repeated inside a word.
func CutLetterLoops(s string) string {
	rs := []rune(s)
	out := make([]rune, 0, len(rs))
	for i := 0; i < len(rs); {
		n, group := 0, 1
		for ; group <= loopGroup; group++ {
			if n = letterRuns(rs[i:], group); n > loopLetters {
				break
			}
		}
		if n <= loopLetters {
			out = append(out, rs[i])
			i++
			continue
		}
		out = append(out, rs[i:i+loopKeep*group]...)
		i += n * group
	}
	if len(out) == len(rs) {
		return s
	}
	return string(out)
}

// letterRuns is how many times in a row rs starts with its first n runes, 0
// when they aren't all letters or marks.
func letterRuns(rs []rune, n int) int {
	if len(rs) < n {
		return 0
	}
	for _, r := range rs[:n] {
		if !unicode.IsLetter(r) && !unicode.IsMark(r) {
			return 0
		}
	}
	k := 1
	for j := n; j+n <= len(rs); j += n {
		for x := range n {
			if rs[j+x] != rs[x] {
				return k
			}
		}
		k++
	}
	return k
}

// cutPhrases keeps limit copies of a phrase that comes more often in a row.
func cutPhrases(s string, limit int) string {
	// Each word's start in s and its normal form. A mark on its own ("-")
	// belongs to the word before it.
	var starts []int
	var words []string
	at := 0
	for _, f := range strings.Fields(s) {
		start := at + strings.Index(s[at:], f)
		at = start + len(f)
		w := Normalize(f)
		if w == "" && len(words) > 0 {
			continue
		}
		starts, words = append(starts, start), append(words, w)
	}
	if limit >= len(words) {
		return s
	}
	starts = append(starts, len(s))
	var b strings.Builder
	from, cut := 0, false // from: the start of what isn't written yet
	for i := 0; i < len(words); {
		n, phrase := 0, 1
		for ; phrase <= loopPhrase && i+phrase*(limit+1) <= len(words); phrase++ {
			if n = wordRuns(words[i:], phrase); n > limit {
				break
			}
		}
		if n <= limit {
			i++
			continue
		}
		b.WriteString(strings.TrimRightFunc(s[from:starts[i+limit*phrase]], unicode.IsSpace))
		b.WriteString(" … ")
		i += n * phrase
		from, cut = starts[i], true
	}
	if !cut {
		return s
	}
	b.WriteString(s[from:])
	return strings.TrimSpace(b.String())
}

// wordRuns is how many times in a row words starts with its first n words.
func wordRuns(words []string, n int) int {
	k := 1
	for j := n; j+n <= len(words); j += n {
		for x := range n {
			if words[j+x] != words[x] {
				return k
			}
		}
		k++
	}
	return k
}
