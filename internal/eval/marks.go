package eval

import (
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
)

// Mark is a reader's word on one pair of transcripts.
type Mark byte

// What a reader can say: one text is better, both are as good, both are
// useless.
const (
	MarkA    Mark = 'A'
	MarkB    Mark = 'B'
	MarkSame Mark = '='
	MarkBad  Mark = 'x'
)

// ParseMarks reads the line the reader's page makes, such as "1A 2= 3B 4x":
// a pair's number and its mark.
func ParseMarks(line string) (map[int]Mark, error) {
	marks := map[int]Mark{}
	for _, f := range strings.FieldsFunc(line, func(r rune) bool { return strings.ContainsRune(" \t\r\n,;", r) }) {
		n, err := strconv.Atoi(f[:len(f)-1])
		m := Mark(f[len(f)-1])
		switch m {
		case 'a', 'b':
			m -= 'a' - 'A'
		case 'X':
			m = MarkBad
		}
		if err != nil || n < 1 || m != MarkA && m != MarkB && m != MarkSame && m != MarkBad {
			return nil, fmt.Errorf("mark %q isn't a pair's number followed by A, B, = or x", f)
		}
		if _, ok := marks[n]; ok {
			return nil, fmt.Errorf("pair %d has two marks", n)
		}
		marks[n] = m
	}
	if len(marks) == 0 {
		return nil, fmt.Errorf(`no marks: they look like "1A 2= 3B 4x"`)
	}
	return marks, nil
}

// TextPair is a pair of transcripts by its number. SecondFirst: text A is
// the second model's.
type TextPair struct {
	Place       int
	SecondFirst bool
	Long, Loud  bool
	// Account is whose video it is, to see whether one account decides. It
	// is never printed.
	Account string
	// Groups are what it is counted in besides all, by name.
	Groups []string
}

// wins counts marks by the model they speak for.
type wins struct{ second, first, same, bad int }

func (w *wins) add(p TextPair, m Mark) {
	switch {
	case m == MarkSame:
		w.same++
	case m == MarkBad:
		w.bad++
	case (m == MarkA) == p.SecondFirst:
		w.second++
	default:
		w.first++
	}
}

func (w wins) total() int { return w.second + w.first + w.same + w.bad }

// WriteMarks says how often each model's transcript was the better one, and
// whether that is enough to decide. last is the last number ever given: a
// mark for a pair that is gone since (its video was erased) is left out,
// one for a number never given is an error.
func WriteMarks(w io.Writer, second, first string, pairs []TextPair, last int, marks map[int]Mark) error {
	var all, long, loud wins
	accounts := map[string]wins{}
	seen := 0
	for _, p := range pairs {
		m, ok := marks[p.Place]
		if !ok {
			continue
		}
		seen++
		all.add(p, m)
		if p.Long {
			long.add(p, m)
		}
		if p.Loud {
			loud.add(p, m)
		}
		x := accounts[p.Account]
		x.add(p, m)
		accounts[p.Account] = x
	}
	for n := range marks {
		if n > last {
			return fmt.Errorf("there is no pair %d: the last one is %d (is this line from another page?)", n, last)
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s (new) beside %s (today's): %d pairs marked", second, first, seen)
	if n := len(pairs) - seen; n > 0 {
		fmt.Fprintf(&b, ", %d not", n)
	}
	if n := len(marks) - seen; n > 0 {
		fmt.Fprintf(&b, "; %d marks left out, their videos are gone", n)
	}
	fmt.Fprintf(&b, "\n\n%-32s %6s %6s %6s\n", "", "all", "long", "loud")
	for _, r := range []struct {
		name string
		n    func(wins) int
	}{
		{"new model better", func(x wins) int { return x.second }},
		{"today's better", func(x wins) int { return x.first }},
		{"as good as each other", func(x wins) int { return x.same }},
		{"both useless", func(x wins) int { return x.bad }},
		{"marked", wins.total},
	} {
		fmt.Fprintf(&b, "%-32s %6d %6d %6d\n", r.name, r.n(all), r.n(long), r.n(loud))
	}
	b.WriteString("(long: over a minute; loud: music or noise behind the speech, told from the sound, right about 7 times in 10)\n\n")
	b.WriteString(verdict(all, "wrote the better text", "videos"))
	b.WriteString("The groups are too small to decide on by themselves.\n")
	b.WriteString(byAccount(all, accounts))
	_, err := io.WriteString(w, b.String())
	return err
}

// WriteReadingMarks says the same of two models' readings of texts, where
// they differ, and how the marks went in each of the pairs' groups. last: see
// WriteMarks.
func WriteReadingMarks(w io.Writer, second string, pairs []TextPair, last int, marks map[int]Mark) error {
	var all wins
	groups := map[string]*wins{}
	for n := range marks {
		if n > last {
			return fmt.Errorf("there is no text %d: the last one is %d (is this line from another page?)", n, last)
		}
	}
	for _, p := range pairs {
		m, ok := marks[p.Place]
		if !ok {
			continue
		}
		all.add(p, m)
		for _, g := range p.Groups {
			if groups[g] == nil {
				groups[g] = &wins{}
			}
			groups[g].add(p, m)
		}
	}
	_, err := fmt.Fprintf(w, "%s beside today's model: %d of %d texts marked\n  %d better, %d today's better, %d as good as each other, %d both wrong\n%s\n",
		second, all.total(), len(pairs), all.second, all.first, all.same, all.bad, verdict(all, "gave the better reading", "texts"))
	if err != nil || len(groups) == 0 {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%-30s %8s %8s %8s %8s %8s  %s\n", "", "marked", "new", "today's", "alike", "wrong", "decided")
	for _, g := range slices.Sorted(maps.Keys(groups)) {
		x := *groups[g]
		decided := "no"
		if n, k := x.second+x.first, max(x.second, x.first); n > 0 && signTest(k, n) < 0.05 {
			if decided = "new"; x.first > x.second {
				decided = "today's"
			}
		}
		fmt.Fprintf(&b, "%-30s %8d %8d %8d %8d %8d  %s\n", g, x.total(), x.second, x.first, x.same, x.bad, decided)
	}
	b.WriteString("(new, today's: whose reading is the better one; decided: so many would go one way by luck less than once in 20 such tests)\n\n")
	_, err = io.WriteString(w, b.String())
	return err
}

// verdict puts the marks in words. did is what the better model did, what
// the things marked. Only the pairs where one was better say which model is;
// the question is whether as many could have gone one way by luck (a sign
// test).
func verdict(x wins, did, what string) string {
	n, k := x.second+x.first, max(x.second, x.first)
	if x.total() == 0 {
		return "Nothing to decide on: no pair is marked.\n"
	}
	var b strings.Builder
	need := needed(n)
	switch {
	case n > 0 && signTest(k, n) < 0.05:
		who := "the new model"
		if x.first > x.second {
			who = "today's model"
		}
		fmt.Fprintf(&b, "Enough to decide: %s %s in %d of the %d pairs where one was better. Two equally good models would differ that much less than once in 20 such tests.\n", who, did, k, n)
	case need > n:
		fmt.Fprintf(&b, "Not enough to say which is better: one was better in only %d pairs, too few whichever way they go.\n", n)
	default:
		fmt.Fprintf(&b, "Not enough to say which is better: of the %d pairs where one was better, the leading model has %d, and it takes %d to rule out luck.\n", n, k, need)
	}
	if n > 0 {
		lo, hi := shareRange(x.second, n)
		fmt.Fprintf(&b, "On all such %s the new model would be the better one in %.0f%% to %.0f%% of the pairs that differ (95 of 100 such ranges hold the true share).\n", what, lo*100, hi*100)
	}
	if x.bad*4 >= x.total() {
		fmt.Fprintf(&b, "Mind that both were useless in %d of %d: neither is good enough for those %s.\n", x.bad, x.total(), what)
	}
	return b.String()
}

// byAccount says how the accounts went, and whether the decision still holds
// without the one account that counts most for it: an account's videos often
// sound alike, so several of them are less than as many separate answers.
func byAccount(all wins, accounts map[string]wins) string {
	if all.total() == 0 {
		return ""
	}
	var second, first int
	k, n, worst := 0, 0, -1.0
	for _, x := range accounts {
		switch {
		case x.second > x.first:
			second++
		case x.first > x.second:
			first++
		}
		lead, pairs := all.second-x.second, all.second+all.first-x.second-x.first
		if all.first > all.second {
			lead = all.first - x.first
		}
		if p := signTest(lead, pairs); p > worst {
			k, n, worst = lead, pairs, p
		}
	}
	out := fmt.Sprintf("By account (%d): the new model is ahead in %d, today's in %d, neither in %d.\n", len(accounts), second, first, len(accounts)-second-first)
	switch {
	case signTest(max(all.second, all.first), all.second+all.first) >= 0.05:
	case worst < 0.05:
		out += "The decision holds without any one of these accounts.\n"
	default:
		out += fmt.Sprintf("Mind that one account decides it: without its videos the leading model has %d of %d, which isn't enough.\n", k, n)
	}
	return out
}

// signTest is the chance that of n pairs k or more go to the same one of two
// equally good models.
func signTest(k, n int) float64 { return min(1, 2*tail(k, n, 0.5)) }

// tail is the chance that a model better in a share p of the pairs has k or
// more of n.
func tail(k, n int, p float64) float64 {
	sum, term := 0.0, 1.0 // C(n, i), from i = n down
	for i := n; i >= k; i-- {
		sum += term * math.Pow(p, float64(i)) * math.Pow(1-p, float64(n-i))
		term *= float64(i) / float64(n-i+1)
	}
	return sum
}

// needed is how many of n pairs one model has to win; n+1 when even all of
// them say too little.
func needed(n int) int {
	for k := (n + 1) / 2; k <= n; k++ {
		if signTest(k, n) < 0.05 {
			return k
		}
	}
	return n + 1
}

// shareRange is the 95% range of a share seen k times in n (Clopper and
// Pearson's): it leaves out one half exactly when signTest is under 0.05.
func shareRange(k, n int) (lo, hi float64) {
	least := func(k int) float64 { // the share at which k or more of n is a chance of 1 in 40
		if k == 0 {
			return 0
		}
		a, b := 0.0, 1.0
		for range 40 {
			if m := (a + b) / 2; tail(k, n, m) < 0.025 {
				a = m
			} else {
				b = m
			}
		}
		return a
	}
	return least(k), 1 - least(n-k)
}
