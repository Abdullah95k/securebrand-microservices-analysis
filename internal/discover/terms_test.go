package discover

import (
	"slices"
	"strings"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/entities"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

func keys(ts []Term, kind string) []string {
	var out []string
	for _, t := range ts {
		if t.Kind == kind {
			out = append(out, t.Key)
		}
	}
	return out
}

// TestExtract: hashtags from the record and the text, once each; phrases
// of up to three words that never span a stop word, punctuation, a tagged
// account, a link, a handle, a phone number or an e-mail address; numbers
// and short single words left out; Arabic letter forms folded in the key,
// the spelling kept as written.
func TestExtract(t *testing.T) {
	text := "Sara Ahmed باقة الإنترنت الجديدة من زين، رائعة! #زين_كاش #زين_كاش https://x.com/a @someone 07701234567 a@b.co 2026 هي ok"
	remove := []textnorm.Span{{Start: 0, End: len("Sara Ahmed")}}
	ts := Extract(text, []string{"#ZainCash"}, remove, 3)
	tags := keys(ts, KindHashtag)
	if !slices.Equal(tags, []string{"#zaincash", "#زين_كاش"}) {
		t.Fatalf("hashtags %v", tags)
	}
	phrases := keys(ts, KindPhrase)
	for _, want := range []string{"باقه", "الانترنت", "الجديده", "باقه الانترنت", "الانترنت الجديده", "باقه الانترنت الجديده", "زين", textnorm.Normalize("رائعة")} {
		if !slices.Contains(phrases, want) {
			t.Errorf("phrase %q missing from %v", want, phrases)
		}
	}
	for _, bad := range []string{"sara", "ahmed", "sara ahmed", "الجديده من", "الجديده زين", "زين رائعه", "x", "com", "someone", "2026", "ok", "هي"} {
		if slices.Contains(phrases, bad) {
			t.Errorf("phrase %q should be left out: %v", bad, phrases)
		}
	}
	for _, p := range phrases {
		if strings.ContainsAny(p, "0123456789@") {
			t.Errorf("number or contact in %q", p)
		}
	}
	for _, tm := range ts {
		if tm.Key == "باقه الانترنت" && tm.Spelling != "باقة الإنترنت" {
			t.Errorf("spelling %q, want as written", tm.Spelling)
		}
	}
	// Kurdish function words break phrases too.
	ku := keys(Extract("ئینتەرنێتی خێرا لە کۆڕەک", nil, nil, 3), KindPhrase)
	if slices.Contains(ku, textnorm.Normalize("خێرا لە")) || !slices.Contains(ku, textnorm.Normalize("ئینتەرنێتی خێرا")) {
		t.Errorf("kurdish %v", ku)
	}
	if n := len(Extract(strings.Repeat("كلمة اخرى ثالثة رابعة ", 400), nil, nil, 3)); n > maxTermsPerItem {
		t.Errorf("%d terms from one item", n)
	}
}

// TestMatcher: an item is matched to a group by one of its keywords or an
// unambiguous variant, or by a mention of the group's entity; an ambiguous
// variant alone matches nothing. The owner's terms are known, as written
// and as hashtags.
func TestMatcher(t *testing.T) {
	m := NewMatcher([]Keyword{
		{ID: "zain-iraq:ar:زين", Group: "zain-iraq", Spelling: "زين"},
		{ID: "zain-iraq:ar:زين", Group: "zain-iraq", Spelling: "zain", Variant: true},
		{ID: "zain-iraq:ar:زين", Group: "zain-iraq", Spelling: "جميل", Variant: true, Ambiguous: true},
		{ID: "asiacell:ar:اسياسيل", Group: "asiacell", Spelling: "آسياسيل"},
	}, []entities.Entity{{ID: "fastlink", Name: "Fastlink"}}, []entities.Alias{{Alias: "فاست لينك", EntityID: "fastlink"}})
	if g := m.Groups(); !slices.Equal(g, []string{"asiacell", "zain-iraq"}) {
		t.Fatalf("groups %v", g)
	}
	cases := []struct {
		text      string
		mentioned []string
		want      []string
	}{
		{"عروض زين اليوم", nil, []string{"zain-iraq"}},
		{"ZAIN offers", nil, []string{"zain-iraq"}},
		{"يوم جميل", nil, nil},
		{"اسياسيل وزين", nil, []string{"asiacell", "zain-iraq"}},
		{"لا شيء", []string{"asiacell"}, []string{"asiacell"}},
	}
	for _, c := range cases {
		if got := m.Match(c.text, c.mentioned); !slices.Equal(got, c.want) {
			t.Errorf("Match(%q, %v) = %v, want %v", c.text, c.mentioned, got, c.want)
		}
	}
	if r := m.Recent("خدمة فاست لينك"); len(r) != 1 || r[0].EntityID != "fastlink" {
		t.Errorf("recent %v", r)
	}
	for _, k := range []string{"زين", "zain", "#zain", "جميل", "اسياسيل"} {
		if !m.Own(k) {
			t.Errorf("%q not known as the owner's", k)
		}
	}
	if m.Own("باقه") {
		t.Error("a stranger's term known as the owner's")
	}
	if !m.HoldsOwn("عرض زين الجديد") || !m.HoldsOwn("zain cash") || m.HoldsOwn("زينب") || m.HoldsOwn("باقه الانترنت") {
		t.Error("HoldsOwn")
	}
}

// TestDay: a term's items, authors and sources in each matched group
// (authors and sources capped), unmatched items counted but not their
// terms, approved entities found with their IDs; the kept rows; pruning
// past the memory bound; the background count.
func TestDay(t *testing.T) {
	m := NewMatcher([]Keyword{{ID: "z", Group: "zain-iraq", Spelling: "زين"}},
		[]entities.Entity{{ID: "fastlink", Name: "Fastlink"}}, []entities.Alias{{Alias: "فاست لينك", EntityID: "fastlink"}})
	d := NewDay(3, 0)
	for i := 0; i < 12; i++ {
		d.Add(Item{Text: "زين عرض الشتاء", Author: []byte{byte(i)}, Source: []string{"p1", "p2", "p3", "p4", "p5"}[i%5]}, m)
	}
	d.Add(Item{Text: "زين مع فاست لينك", Source: "p1"}, m)
	d.Add(Item{Text: "عرض الشتاء بلا علامة", Author: []byte{1}, Source: "p1"}, m)
	if d.Items != 14 || d.Matched != 13 || d.Groups["zain-iraq"] != 13 {
		t.Fatalf("items %d, matched %d, groups %v", d.Items, d.Matched, d.Groups)
	}
	rows := d.Rows(2, 100)
	var winter, fast *Row
	for i, r := range rows {
		switch {
		case r.Kind == KindPhrase && r.Term == "عرض الشتاء":
			winter = &rows[i]
		case r.Kind == KindEntity:
			fast = &rows[i]
		}
	}
	if winter == nil || winter.Items != 12 || winter.Authors != maxAuthors || winter.Sources != maxSources {
		t.Fatalf("winter offer %+v", winter)
	}
	if fast == nil || fast.EntityID != "fastlink" || fast.Term != "fastlink" || fast.Items != 1 || fast.Authors != 0 {
		t.Fatalf("entity row %+v (kept below min_daily_items)", fast)
	}
	if rows := d.Rows(2, 1); len(rows) != 2 {
		t.Fatalf("capped rows %+v", rows)
	}
	p := NewDay(1, 100)
	for i := 0; i < 1200; i++ {
		p.Add(Item{Text: "زين " + strings.Repeat("ب", 3) + string(rune('ا'+i%30)) + string(rune('ا'+i/30%30))}, m)
	}
	if p.Pruned == 0 || len(p.terms) > 100 {
		t.Fatalf("pruned %d times, %d terms held", p.Pruned, len(p.terms))
	}
	b := NewBackground([]string{"عرض الشتاء", "#زين_كاش"}, 3)
	b.Add(Item{Text: "عرض الشتاء #زين_كاش"})
	b.Add(Item{Text: "عرض الشتاء"})
	b.Add(Item{Text: "شيء اخر"})
	if b.Items != 3 || b.Terms["عرض الشتاء"] != 2 || b.Terms["#زين_كاش"] != 1 || len(b.Terms) != 2 {
		t.Fatalf("background %d %v", b.Items, b.Terms)
	}
}
