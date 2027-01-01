package marks

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

func TestHard(t *testing.T) {
	for text, want := range map[string]string{
		"خوش شبكة 😂":       DrawnJoking,
		"ههههه عاشت ايدكم": DrawnJoking,
		"Haha good one":    DrawnJoking,
		"😂😂😂":              "",
		"❤️":               "",
		"الخدمة زينة بس غالية هواي":     DrawnTurning,
		"التطبيق جميل ولكن بطيء":        DrawnTurning,
		"شوكت يفتح المحل يوم الجمعة؟":   DrawnAsking,
		"الله يرحمه ويصبر اهله واحبابه": DrawnAsking,
		"بس":         DrawnShort,
		"عاشت ايدكم": DrawnShort,
		"الكهرباء مقطوعة من الصبح عدنا":   "",
		"البسمة على وجوه الاطفال اجمل شي": "", // "بس" inside a word
	} {
		if got := Hard(text); got != want {
			t.Errorf("%q: %q, want %q", text, got, want)
		}
	}
}

func TestDraw(t *testing.T) {
	var pool []core.Item
	add := func(p, text string, n int) {
		for range n {
			i := len(pool)
			pool = append(pool, core.Item{ContentID: fmt.Sprint(p, i), Platform: p, Kind: core.KindComment, ThreadID: fmt.Sprint("post", i), ParentID: fmt.Sprint("post", i), Text: text})
		}
	}
	for range 30 {
		add("tiktok", "الكهرباء مقطوعة من الصبح عدنا", 8)
		add("tiktok", "خوش خدمة 😂", 1)
		add("tiktok", "شوكت يفتح المحل؟", 1)
	}
	add("youtube", "عاشت ايدكم", 3)
	same := pool[0]
	same.ContentID = "again"
	post := pool[0]
	post.Kind, post.ThreadID = core.KindPost, "other"
	pool = append([]core.Item{pool[0], same, post}, pool[1:]...)
	got := Draw(pool, 21)
	why := map[string]int{}
	seen := map[string]bool{}
	for _, d := range got {
		why[d.Item.Platform+" "+d.Why]++
		if seen[d.Item.ContentID] || d.Item.ContentID == "again" || d.Item.Kind == core.KindPost {
			t.Errorf("%s drawn", d.Item.ContentID)
		}
		seen[d.Item.ContentID] = true
	}
	if want := map[string]int{"tiktok plain": 11, "tiktok joking": 5, "tiktok asking": 5, "youtube plain": 3}; !reflect.DeepEqual(why, want) {
		t.Errorf("%v, want %v", why, want)
	}
	// Too few hard ones: chance makes them up.
	if n := len(Draw(pool, 150)); n != 153 {
		t.Errorf("%d drawn", n)
	}
}

func TestCards(t *testing.T) {
	cards := Cards(500, 50)
	if !reflect.DeepEqual(cards, Cards(500, 50)) {
		t.Error("another order the second time")
	}
	first, again := map[int]int{}, 0
	for i, c := range cards {
		if !c.Again {
			if _, twice := first[c.Place]; twice {
				t.Errorf("comment %d twice as new", c.Place)
			}
			first[c.Place] = i
			continue
		}
		again++
		at, ok := first[c.Place]
		if !ok || i-at < 50 {
			t.Errorf("comment %d comes again at %d, first at %d", c.Place, i, at)
		}
	}
	if len(first) != 500 || again != 50 {
		t.Errorf("%d comments, %d again", len(first), again)
	}
	late := slices.IndexFunc(cards, func(c Card) bool { return c.Again })
	if late < 300 || cards[549].Place == 0 {
		t.Errorf("the first one comes again at %d", late)
	}
	if n := len(Cards(4, 50)); n != 6 {
		t.Errorf("%d cards", n)
	}
}

func TestParse(t *testing.T) {
	yes, no := true, false
	got, err := Parse(strings.Fields("1p 2nai 30o 4u 5ps 6nhm 7ok 8pr 9nmirh"))
	want := map[int]Mark{1: {Mood: "positive"}, 2: {Mood: "negative", Advertising: true, Insult: true}, 30: {Mood: "neutral"}, 4: {Mood: Unclear}, 5: {Mood: "positive", Spam: true},
		6: {Mood: "negative", Hate: &yes, Sarcasm: &no, Names: &yes}, 7: {Mood: "neutral", Hate: &no, Sarcasm: &no, Names: &no},
		8: {Mood: "positive", Hate: &no, Sarcasm: &yes}, 9: {Mood: "negative", Insult: true, Hate: &yes, Sarcasm: &yes, Names: &yes}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%v, %v", got, err)
	}
	for _, bad := range []string{"p", "1", "1x", "0p", "1pp", "1paa", "1p 1n", "1 p", "-1p", "99999999999999999999p", "1nmk", "1nhh", "1h"} {
		if got, err := Parse(strings.Fields(bad)); err == nil {
			t.Errorf("%q passes: %v", bad, got)
		}
	}
}

func TestScores(t *testing.T) {
	if got := (Same{Right: 38, Of: 40}).String(); got != "95 (83-99)" {
		t.Error(got)
	}
	if got := (Same{}).String(); got != "-" {
		t.Error(got)
	}
	var b Beside
	for i := range 100 {
		b.Add(i >= 20, i < 90) // the first is right in 80, the second in 90
	}
	if d, m := b.Points(); b.Won != 20 || b.Lost != 10 || d != 10 || m < 10.4 || m > 10.7 {
		t.Errorf("%+v: %v ± %v", b, d, m)
	}
}
