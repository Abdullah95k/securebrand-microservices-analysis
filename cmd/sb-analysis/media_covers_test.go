package main

import (
	"strings"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/media"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
)

// TestPrintCovers: the report says what passes, and prints counts, never a name.
func TestPrintCovers(t *testing.T) {
	r := func(names ...string) *core.MediaResult {
		m := &core.MediaResult{Sentiment: "neutral", TextInImage: "نص", Topics: []string{"other"}}
		for _, n := range names {
			m.Entities = append(m.Entities, core.Entity{ID: n, Name: n})
		}
		return m
	}
	ways := [3]media.CoverWay{{Name: "cover alone", Requests: 10, USD: 0.01}, {Name: "video alone", Requests: 10, USD: 0.01},
		{Name: "both in one", Requests: 10, USD: 0.012, Usage: provider.Usage{CacheReadTokens: 1000}}}
	for _, c := range []struct {
		both *core.MediaResult
		want string
	}{{r("secretname", "b"), "names on our list: PASSES"}, {r("b"), "names on our list: DOESN'T PASS"}} {
		var posts []media.CoverReading
		for range 5 {
			posts = append(posts, media.CoverReading{{r("secretname"), r("secretname")}, {r("b"), r("b")}, {c.both, c.both}})
		}
		var b strings.Builder
		if err := printCovers(&b, posts, ways, 3); err != nil {
			t.Fatal(err)
		}
		out := strings.Join(strings.Fields(b.String()), " ")
		for _, want := range []string{c.want, "topics: PASSES", "5 of them have all six answers", "3 others passed over", "saved by one request $0.800 $0.400",
			"names on our list 2.00", "names on our list 100 5"} {
			if !strings.Contains(out, want) {
				t.Errorf("no %q in\n%s", want, b.String())
			}
		}
		if strings.Contains(out, "secretname") {
			t.Error("a name is printed")
		}
		t.Log("\n" + b.String())
	}
}
