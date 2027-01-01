package main

import (
	"context"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// checkWritingSheet: a run of eight pictures, in each of which today's model
// read "خصم كبير جدا اليوم", two others "خصم كبير", and our own "خصم كبير /
// ٥٠ off".
func checkWritingSheet(t *testing.T, st *store.Store, run string) {
	t.Helper()
	ctx := context.Background()
	s, err := writingsOf(ctx, st, run, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(s.pictures) != 8 || s.ways[0] != "today" {
		t.Fatalf("%d pictures, readers %q", len(s.pictures), s.ways)
	}
	var page strings.Builder
	if n, err := s.page(ctx, &page, st, run, 6); err != nil || n != 6 {
		t.Fatal(n, err)
	}
	html := page.String()
	if n := strings.Count(html, `data-kind="p"`); n != 6 {
		t.Errorf("%d cards", n)
	}
	// The same text from two readers is there once.
	if n := strings.Count(html, `<div class="read"`); n != 6*3 {
		t.Errorf("%d texts", n)
	}
	for _, x := range append([]string{"stand-in", "writing:", "own/", "claude"}, s.ways[1:]...) {
		if strings.Contains(html, x) {
			t.Errorf("the page says who read what: %q", x)
		}
	}
	if regexp.MustCompile(`https?://`).MatchString(html) {
		t.Error("the page points to the network")
	}
	// The same call makes the same page.
	var again strings.Builder
	if _, err := s.page(ctx, &again, st, run, 6); err != nil || again.String() != html {
		t.Error("another page", err)
	}
	// Today's text is always right, our own has a mistake, the others' are
	// useless.
	line, first := []string{s.code}, ""
	for _, p := range s.pictures {
		m := make([]byte, len(p.texts))
		for way, i := range p.by {
			switch {
			case way == "today":
				m[i] = 'a'
			case strings.HasPrefix(way, "writing:"):
				m[i] = 'b'
			default:
				m[i] = 'd'
			}
		}
		line = append(line, strconv.Itoa(p.number)+string(m))
		if first == "" {
			first = line[1]
		}
	}
	var b strings.Builder
	if err := s.score(&b, strings.Join(append(line, "99ab"), " ")); err != nil {
		t.Fatal(err)
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	for _, want := range []string{"8 pictures marked by a person; 1 more aren't there any more", "today 8 8 0 0 0 100% (68 to 100)",
		"writing:stand-in 8 0 8 0 0 100% (68 to 100)", "own/good@none 8 0 0 0 8 0% (0 to 32)", "reader better the same worse", "writing:stand-in 0 0 8"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
	for _, bad := range []string{"", s.code, "W000000 " + first, s.code + " " + first + " " + first, s.code + " 1a", s.code + " xab", s.code + " 1xyz"} {
		if err := s.score(io.Discard, bad); err == nil {
			t.Errorf("took %q", bad)
		}
	}
	// Only some readers: another page, so another code. Today's is always on.
	few, err := writingsOf(ctx, st, run, "writing:stand-in")
	if err != nil || len(few.ways) != 2 || few.ways[0] != "today" || few.code == s.code || len(few.pictures[0].texts) != 2 {
		t.Errorf("only our own reader beside today's model: %+v, %v", few, err)
	}
	if _, err := writingsOf(ctx, st, run, "own/nobody"); err == nil {
		t.Error("took a reader the run doesn't have")
	}
	// No more than one sitting: 1,800 seconds.
	long := *s
	long.pictures = slices.Clone(s.pictures)
	for i := range long.pictures {
		long.pictures[i].texts = []string{strings.Repeat("كلمة ", 3000)} // 613 seconds
	}
	if n, err := long.page(ctx, io.Discard, st, run, 6); err != nil || n != 2 {
		t.Errorf("%d long pictures in one sitting: %v", n, err)
	}
	if n, err := st.ClearTrialCopies(ctx, run); err != nil || n != 8 {
		t.Errorf("%d copies deleted: %v", n, err)
	}
	if _, err := s.page(ctx, io.Discard, st, run, 6); err == nil || !strings.Contains(err.Error(), "no copy") {
		t.Errorf("a page without copies: %v", err)
	}
}
