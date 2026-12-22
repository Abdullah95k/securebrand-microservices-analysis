package eval

import (
	"math"
	"strings"
	"testing"
)

func TestParseMarks(t *testing.T) {
	m, err := ParseMarks(" 1A 2=,3b\n4X ")
	if err != nil || len(m) != 4 || m[1] != MarkA || m[2] != MarkSame || m[3] != MarkB || m[4] != MarkBad {
		t.Fatalf("%v %v", m, err)
	}
	for _, bad := range []string{"", "A", "1", "0A", "-1A", "1C", "1A 1B", "1 A", "1م"} {
		if m, err := ParseMarks(bad); err == nil {
			t.Errorf("%q: %v", bad, m)
		}
	}
}

// The chances of a sign test, as any table has them.
func TestSignTest(t *testing.T) {
	for _, c := range []struct {
		k, n int
		want float64
	}{{21, 30, 0.0428}, {20, 30, 0.0987}, {9, 10, 0.0215}, {6, 6, 0.0313}, {5, 10, 1}} {
		if got := signTest(c.k, c.n); math.Abs(got-c.want) > 0.0001 {
			t.Errorf("%d of %d: %.4f, want %.4f", c.k, c.n, got, c.want)
		}
	}
	for n, want := range map[int]int{30: 21, 20: 15, 6: 6, 5: 6, 0: 1} {
		if got := needed(n); got != want {
			t.Errorf("of %d: %d needed, want %d", n, got, want)
		}
	}
}

func TestShareRange(t *testing.T) {
	for _, c := range []struct {
		k, n   int
		lo, hi float64
	}{{7, 8, 0.4735, 0.9968}, {15, 30, 0.3130, 0.6870}, {0, 10, 0, 0.3085}, {10, 10, 0.6915, 1}} {
		if lo, hi := shareRange(c.k, c.n); math.Abs(lo-c.lo) > 0.0001 || math.Abs(hi-c.hi) > 0.0001 {
			t.Errorf("%d of %d: %.4f to %.4f, want %.4f to %.4f", c.k, c.n, lo, hi, c.lo, c.hi)
		}
	}
	for n := 1; n <= 40; n++ {
		for k := (n + 1) / 2; k <= n; k++ {
			if lo, _ := shareRange(k, n); (lo > 0.5) != (signTest(k, n) < 0.05) {
				t.Errorf("%d of %d: the range starts at %.4f, the test says %.4f", k, n, lo, signTest(k, n))
			}
		}
	}
}

func TestWriteMarks(t *testing.T) {
	// Half of the pairs call the new model's text A.
	var pairs []TextPair
	for i := 1; i <= 30; i++ {
		pairs = append(pairs, TextPair{Place: i, SecondFirst: i%2 == 0, Long: i <= 8, Loud: i > 22})
	}
	say := func(second, first, same, bad int) map[int]Mark {
		m, i := map[int]Mark{}, 0
		for _, g := range []struct {
			n int
			f func(p TextPair) Mark
		}{
			{second, func(p TextPair) Mark { return map[bool]Mark{true: MarkA, false: MarkB}[p.SecondFirst] }},
			{first, func(p TextPair) Mark { return map[bool]Mark{true: MarkB, false: MarkA}[p.SecondFirst] }},
			{same, func(TextPair) Mark { return MarkSame }}, {bad, func(TextPair) Mark { return MarkBad }},
		} {
			for range g.n {
				m[pairs[i].Place] = g.f(pairs[i])
				i++
			}
		}
		return m
	}
	text := func(m map[int]Mark) string {
		var b strings.Builder
		if err := WriteMarks(&b, "new", "old", pairs, 32, m); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	for _, c := range []struct {
		m    map[int]Mark
		want []string
	}{
		{say(18, 4, 6, 2), []string{"30 pairs marked\n", "Enough to decide: the new model wrote the better text in 18 of the 22", "\nnew model better                     18      8      0\n"}},
		{say(3, 20, 7, 0), []string{"Enough to decide: today's model wrote the better text in 20 of the 23"}},
		{say(12, 8, 2, 8), []string{"has 12, and it takes 15 to rule out luck", "both were useless in 8 of 30"}},
		{say(4, 1, 15, 0), []string{"20 pairs marked, 10 not", "one text was better in only 5 pairs"}},
		{map[int]Mark{31: MarkA}, []string{"0 pairs marked, 30 not; 1 marks left out", "no pair is marked"}},
	} {
		got := text(c.m)
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("no %q in:\n%s", w, got)
			}
		}
	}
	if err := WriteMarks(&strings.Builder{}, "new", "old", pairs, 32, map[int]Mark{33: MarkA}); err == nil {
		t.Error("a number never given was taken")
	}
}
