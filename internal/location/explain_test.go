package location

import (
	"strings"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// TestExplain: every sign decides a place of its own, and where a checked
// sign says the same, it is the one that decided.
func TestExplain(t *testing.T) {
	l := lists(t)
	seen := map[Sign]bool{}
	for _, c := range []struct {
		p    Profile
		want string
		by   Sign
	}{
		{Profile{StatedCountryCode: "IQ"}, "IQ", SignCountry},
		{Profile{Location: Place{City: "Basra"}}, "IQ/IQ-BA/Basra", SignLocation},
		{Profile{Location: Place{CountryCode: "jo"}}, "JO", SignLocation},
		{Profile{Addresses: []string{"الكرادة، شارع 62"}}, "IQ/IQ-BG/Baghdad", SignAddress},
		{Profile{Bio: "من البصرة"}, "IQ/IQ-BA/Basra", SignBio},
		{Profile{DisplayName: "Erbil News"}, "IQ/IQ-AR/Erbil", SignName},
		{Profile{Bio: "🇮🇶"}, "IQ", SignFlag},
		{Profile{DisplayName: "احمد العراقي"}, "IQ", SignFlag},
		{Profile{Phones: []string{"+964 770 123 4567"}}, "IQ", SignPhone},
		{Profile{Links: []Link{{Domain: "shop.iq"}}}, "IQ", SignDomain},

		{Profile{Handle: "basra.news"}, "IQ/IQ-BA/Basra", SignHandle},
		{Profile{Handle: "iraq.news"}, "IQ", SignHandle},
		{Profile{Bio: "نخدمكم في الحارثية"}, "IQ/IQ-BG/Baghdad", SignNewName},
		{Profile{Addresses: []string{"الحارثية"}}, "IQ/IQ-BG/Baghdad", SignNewName},
		{Profile{Bio: "فرع الكوت"}, "IQ/IQ-WA/Kut", SignCue},
		{Profile{Bio: "مقرنا العراق"}, "IQ", SignBio}, // without the cue it is there too, like a flag
		{Profile{DisplayName: "Kut News"}, "IQ/IQ-WA/Kut", SignTrade},
		{Profile{DisplayName: "محل علي", Bio: "0770 123 4567"}, "IQ", SignPhoneLocal},
		{Profile{Bio: "964 770 123 4567"}, "IQ", SignPhone964},
		{Profile{Phones: []string{"+964 1 717 1234"}}, "IQ/IQ-BG", SignLandline},
		{Profile{Links: []Link{{Domain: "shop.krd"}}}, "IQ", SignKRD},

		// A checked sign says it already.
		{Profile{DisplayName: "اخبار البصرة", Handle: "basra_news"}, "IQ/IQ-BA/Basra", SignName},
		{Profile{StatedCountryCode: "IQ", Handle: "iraq.shop"}, "IQ", SignCountry},
		// It says the country, the unchecked one the town.
		{Profile{StatedCountryCode: "IQ", Handle: "mosul.cars"}, "IQ/IQ-NI/Mosul", SignHandle},
		// Nothing known.
		{Profile{DisplayName: "احمد", Bio: "اهلا"}, "", ""},
	} {
		r, by := l.Explain(c.p)
		if got := strings.TrimRight(r.Country+"/"+r.Subdivision+"/"+r.City, "/"); got != c.want || by != c.by {
			t.Errorf("%+v: %s by %q, want %s by %q", c.p, got, by, c.want, c.by)
		}
		seen[by] = true
	}
	unchecked := 0
	for i, s := range Signs {
		if !seen[s.Sign] || s.Means == "" {
			t.Errorf("no case for %q", s.Sign)
		}
		if s.Sign.Unchecked() {
			unchecked++
		} else if unchecked > 0 {
			t.Errorf("%q, %d: the unchecked ones are last", s.Sign, i)
		}
	}
	if unchecked != 8 || len(seen) != len(Signs)+1 {
		t.Errorf("%d unchecked of %d, %d seen", unchecked, len(Signs), len(seen))
	}
}

// TestUncheckedNames: a + before a name marks it and is no part of it.
func TestUncheckedNames(t *testing.T) {
	l := lists(t)
	n := 0
	for first, ts := range l.index {
		if strings.Contains(first, "+") {
			t.Errorf("%q", first)
		}
		for _, x := range ts {
			if x.added {
				n++
			}
		}
	}
	// Spellings that come to the same after Normalize are one.
	if n < 560 || n > 680 {
		t.Errorf("%d unchecked names", n)
	}
	if l.index[textnorm.Normalize("karada")][0].added != true || l.Governorate("IQ-BA") != "Basra" {
		t.Error("marked or named wrongly")
	}
}
