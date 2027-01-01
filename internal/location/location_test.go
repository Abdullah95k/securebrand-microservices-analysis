package location

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	"gopkg.in/yaml.v3"

	"github.com/abdullah95k/securebrand-microservices-analysis/configs"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

func lists(t *testing.T) *Lists {
	t.Helper()
	l, err := Default()
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// short writes observations as "IQ/IQ-BG/Baghdad", with "~" for flag-like
// ones, sorted.
func short(obs []Observation) []string {
	out := []string{}
	for _, o := range obs {
		s := strings.TrimRight(o.Country+"/"+o.Subdivision+"/"+o.City, "/")
		if o.FlagLike {
			s = "~" + s
		}
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

func TestLoad(t *testing.T) {
	l := lists(t)
	if n := len(l.countries); n != 250 { // ISO 3166-1's 249 and Kosovo
		t.Errorf("countries = %d, want 250", n)
	}
	for _, c := range []string{"IQ", "GB", "US", "PS", "XK"} {
		if !l.IsCountry(c) {
			t.Errorf("%s should be a country", c)
		}
	}
	for _, c := range []string{"EU", "UN", "SU", "YU", "DD", "UK", "ZZ", "iq", "I"} {
		if l.IsCountry(c) {
			t.Errorf("%s should not be a country", c)
		}
	}
}

func TestLoadRejectsConflictsAndBadData(t *testing.T) {
	places := []byte("governorates:\n  - {code: IQ-BG, name: Baghdad, cities: [{city: Baghdad, names: [بغداد]}]}\n  - {code: IQ-BA, name: Basra, cities: [{city: Basra, names: [بغداد]}]}\n")
	if _, err := Load(places, []byte("countries: {}\n")); err == nil || !strings.Contains(err.Error(), "two places") {
		t.Errorf("one name in two governorates: err = %v", err)
	}
	places = []byte("governorates:\n  - {code: IQ-BG, name: Baghdad, cities: [{city: Baghdad, names: [بغداد], cue: [بغدادي]}]}\n")
	if _, err := Load(places, []byte("countries: {}\n")); err == nil || !strings.Contains(err.Error(), "cue") {
		t.Errorf("a cue that is not a name: err = %v", err)
	}
	if _, err := Load([]byte("governorates: []\n"), []byte("countries: {XX: {names: [nowhere]}}\n")); err == nil {
		t.Error("an unknown country code should fail")
	}
}

func TestBio(t *testing.T) {
	l := lists(t)
	cases := []struct {
		bio  string
		want []string
	}{
		// Places, with and without attached clitics.
		{"مطعم في بغداد", []string{"IQ/IQ-BG/Baghdad"}},
		{"ببغداد", []string{"IQ/IQ-BG/Baghdad"}},
		{"وببغداد", []string{"IQ/IQ-BG/Baghdad"}},
		{"من البصرة", []string{"IQ/IQ-BA/Basra"}},
		{"بالبصرة الفيحاء", []string{"IQ/IQ-BA/Basra"}},
		{"مدينة الصدر", []string{"IQ/IQ-BG/Baghdad"}},
		{"Hawler", []string{"IQ/IQ-AR/Erbil"}},
		{"هەولێر", []string{"IQ/IQ-AR/Erbil"}},
		{"Slemani 🏔", []string{"IQ/IQ-SU/Sulaymaniyah"}},
		{"Kurdistan, Duhok", []string{"IQ/IQ-DA/Duhok"}},
		// "Kurdistan" alone is not a place.
		{"كوردستان", []string{}},
		{"Kurdistan", []string{}},
		// Names that are common words need a cue.
		{"الكوت", []string{}},
		{"من الكوت", []string{"IQ/IQ-WA/Kut"}},
		{"بالكوت", []string{"IQ/IQ-WA/Kut"}},
		{"📍الكوت", []string{"IQ/IQ-WA/Kut"}},
		{"العمارة", []string{}},
		{"ساكن العمارة", []string{"IQ/IQ-MA/Amarah"}},
		{"الحلة", []string{}},
		{"في الحلة", []string{"IQ/IQ-BB/Hillah"}},
		{"اللون الرمادي", []string{}},
		{"Soran", []string{}},
		{"based in Soran", []string{"IQ/IQ-AR/Soran"}},
		{"صلاح الدين", []string{}},
		{"محافظة صلاح الدين", []string{"IQ/IQ-SD"}},
		{"ميسان", []string{}},
		{"Najaf", []string{}},
		{"Najaf Governorate", []string{"IQ/IQ-NA/Najaf"}},
		{"Kufa city", []string{"IQ/IQ-NA/Kufa"}},
		{"Al-Qadisiya province", []string{"IQ/IQ-QA"}},
		{"Salahuddin", []string{}},
		{"from Salahuddin", []string{}},
		{"Salahuddin Governorate", []string{"IQ/IQ-SD"}},
		{"in Salah ad-Din", []string{"IQ/IQ-SD"}},
		{"Babel", []string{}},
		{"Sulaimaniyah", []string{"IQ/IQ-SU/Sulaymaniyah"}},
		{"كربلاء", []string{}},
		{"من كربلاء", []string{"IQ/IQ-KA/Karbala"}},
		// Article: "هند" is a name, "الهند" India.
		{"هند", []string{}},
		{"الهند", []string{"~IN"}},
		// Countries in a bio: like a flag without a cue, stated with one.
		{"العراق", []string{"~IQ"}},
		{"من العراق", []string{"IQ"}},
		{"Iraq | Germany", []string{"~DE", "~IQ"}},
		{"📍 Germany", []string{"DE"}},
		{"based in Sweden", []string{"SE"}},
		{"سلطنة عمان", []string{"~OM"}},
		{"عمان", []string{}},
		// Solidarity, politics, products and streets.
		{"فلسطين حرة", []string{}},
		{"الموت لامريكا", []string{}},
		{"صنع في الصين", []string{}},
		{"made in Turkey", []string{}},
		{"شارع فلسطين", []string{}},
		{"Baghdad Street", []string{}},
		{"بغداد - شارع الربيعي", []string{"IQ/IQ-BG/Baghdad"}},
		{"فندق بابل", []string{}},
		{"حي فلسطين", []string{}},
		// Flags and nationality words.
		{"🇮🇶", []string{"~IQ"}},
		{"🇮🇶🇩🇪", []string{"~DE", "~IQ"}},
		{"🇪🇺 🇺🇳", []string{}},
		{"\U0001F3F4\U000E0067\U000E0062\U000E0065\U000E006E\U000E0067\U000E007F", []string{"~GB"}},
		{"عراقي", []string{"~IQ"}},
		{"Saudi", []string{"~SA"}},
		{"Saudi Arabia", []string{"~SA"}},
		// Demonyms are family names.
		{"علي البغدادي", []string{}},
		// Branches and addresses are cues; a business beside some cities' names.
		{"فرع المنصور", []string{"IQ/IQ-BG/Baghdad"}},
		{"العنوان: اليرموك", []string{"IQ/IQ-BG/Baghdad"}},
		{"عنوان الدورة", []string{}},           // a course's title
		{"جامعة الكوفة", []string{"IQ/IQ-NA"}}, // a campus may lie outside its town
		{"طالب في جامعة بغداد", []string{"IQ/IQ-BG"}},
		{"مطعم النجف", []string{"IQ/IQ-NA/Najaf"}},
		{"Kut News", []string{"IQ/IQ-WA/Kut"}},
		{"شركة الزبير", []string{}},
		{"اخبار حديثة", []string{}},
		{"اللهم ارزقنا زيارة كربلاء", []string{}},
		// Districts.
		{"طويريج", []string{"IQ/IQ-KA/Hindiya"}},
		{"قضاء سيد صادق", []string{"IQ/IQ-SU/Said Sadiq"}},
		{"ئاکرێ", []string{"IQ/IQ-DA/Akre"}},
		{"Karada", []string{}}, // "on land" in Turkish
		{"احمد بامرني", []string{}},
		{"جسر ديالى", []string{"IQ/IQ-BG/Baghdad"}},
		{"مدينة الصويرة", []string{"IQ/IQ-WA/Suwaira"}},
		// Towns of their own, beside their governorate's first city too.
		{"سبع البور", []string{"IQ/IQ-BG/Saba al-Bour"}},
		{"ناحية النهروان", []string{"IQ/IQ-BG/Nahrawan"}},
		{"كربلاء - الهندية", []string{"IQ/IQ-KA", "IQ/IQ-KA/Hindiya"}},
		{"البصرة / الزبير", []string{"IQ/IQ-BA", "IQ/IQ-BA/Zubair"}},
		{"البصرة، قضاء الزبير", []string{"IQ/IQ-BA", "IQ/IQ-BA/Zubair"}},
		{"القرنة، البصرة", []string{"IQ/IQ-BA", "IQ/IQ-BA/Qurna"}},
		{"بغداد المنصور", []string{"IQ/IQ-BG/Baghdad"}},
		{"البصرة الحلة", []string{"IQ/IQ-BA/Basra"}},
		{"الهندية", []string{}},
		{"عرصات الهندية", []string{"IQ/IQ-BG/Baghdad"}},
		// A pin after a name, and one for the next line.
		{"Zubair 🇮🇶📍\nKufa", []string{"IQ/IQ-BA/Zubair", "~IQ"}},
		{"🌹📍\nZubair", []string{"IQ/IQ-BA/Zubair"}},
		// A nationality word may describe a thing.
		{"اكلات عراقية", []string{}},
		{"وصفات من المطبخ العراقي", []string{}},
		{"للأمثال الشعبية العراقية", []string{}},
		{"Iraqi street food", []string{}},
		{"ملابس تركية", []string{}},
		{"Iraqi girl, food lover", []string{"~IQ"}},
		{"شاعر عراقي", []string{"~IQ"}},
		{"مطعم عراقي", []string{"~IQ"}},
		// Addresses and other accounts' names aren't the account's place.
		{"https://example.com/news/baghdad", []string{}},
		{"اخبار example.iq/النجف", []string{}},
		{"radio: example.net/najaf-radio", []string{}},
		{"info@basra-example.com", []string{}},
		{"my shop @erbil.shop", []string{}},
		{"Baghdad.Iraq", []string{"IQ/IQ-BG/Baghdad", "~IQ"}},
		{"بغداد https://example.com/mosul", []string{"IQ/IQ-BG/Baghdad"}},
		{"", []string{}},
	}
	for _, c := range cases {
		if got := short(l.Bio(c.bio)); !slices.Equal(got, c.want) {
			t.Errorf("Bio(%q) = %v, want %v", c.bio, got, c.want)
		}
	}
}

func TestName(t *testing.T) {
	l := lists(t)
	cases := []struct {
		name string
		want []string
	}{
		{"Iraq News", []string{"IQ"}},
		{"قناة العراق", []string{"IQ"}},
		{"حيدر 🇮🇶", []string{"~IQ"}},
		{"Ahmed Al-Basri", []string{}},
		{"فلسطين حرة", []string{}},
		{"مطعم بغداد", []string{"IQ/IQ-BG/Baghdad"}},
		{"Rania", []string{}},
		// A quarter no person has checked yet is often part of a person's name.
		{"علي الحارثية", []string{}},
		{"zayona ali", []string{}},
		{"مطعم الحارثية", []string{"IQ/IQ-BG/Baghdad"}},
		{"حي الحارثية", []string{"IQ/IQ-BG/Baghdad"}},
		{"من الحارثية", []string{"IQ/IQ-BG/Baghdad"}},
		{"المطبخ العراقي", []string{}},
	}
	for _, c := range cases {
		got := l.Name(c.name, "")
		for _, o := range got {
			if o.Kind != kindName {
				t.Errorf("Name(%q): kind %v", c.name, o.Kind)
			}
		}
		if s := short(got); !slices.Equal(s, c.want) {
			t.Errorf("Name(%q) = %v, want %v", c.name, s, c.want)
		}
	}
}

// TestHandle: a handle's words name places as a name does; a country there
// counts like a flag, and so does "iq" at its end.
func TestHandle(t *testing.T) {
	l := lists(t)
	for _, c := range []struct {
		name, handle string
		want         []string
	}{
		{"", "basra.news", []string{"IQ/IQ-BA/Basra"}},
		{"", "@erbil_2024", []string{"IQ/IQ-AR/Erbil"}},
		{"", "mosul2020", []string{"IQ/IQ-NI/Mosul"}},
		{"", "flowers.iq", []string{"~IQ"}},
		{"", "flowers_iq1", []string{}},
		{"", "flowers_iraq1", []string{"~IQ"}},
		{"", "iq_test", []string{}},
		// Only whole parts count, and none that the platform made up.
		{"", "iraqnews", []string{}},
		{"", "iraq.news", []string{"~IQ"}},
		{"", "miraqle", []string{}},
		{"", "ali-iq7xz", []string{}},
		{"", "user-3k8uk", []string{}},
		{"", "user-uk4", []string{}},
		{"", "a1iraq2b", []string{}},
		{"", "shop_uk", []string{"~GB"}},
		{"", "new_x7_york", []string{}},
		{"", "zayona_ali", []string{}},
		{"", "germany.iraq", []string{"~DE", "~IQ"}},
		{"", "ali_baghdadi", []string{}},
		{"", "hit.songs", []string{}},
		{"", "100012345678901", []string{}},
		{"مطعم بغداد", "baghdad_rest", []string{"IQ/IQ-BG/Baghdad"}},
		{"ورد", "", []string{}},
	} {
		got := l.Name(c.name, c.handle)
		for _, o := range got {
			if o.Kind != kindName {
				t.Errorf("Name(%q, %q): kind %v", c.name, c.handle, o.Kind)
			}
		}
		if s := short(got); !slices.Equal(s, c.want) {
			t.Errorf("Name(%q, %q) = %v, want %v", c.name, c.handle, s, c.want)
		}
	}
}

func kinds(obs []Observation, k analysisv1.LocationSignalKind) []Observation {
	var out []Observation
	for _, o := range obs {
		if o.Kind == k {
			out = append(out, o)
		}
	}
	return out
}

func TestStatedFields(t *testing.T) {
	l := lists(t)
	cases := []struct {
		name string
		p    Profile
		kind analysisv1.LocationSignalKind
		want []string
	}{
		{"code", Profile{StatedCountryCode: "iq"}, kindStatedCountry, []string{"IQ"}},
		{"bad code falls back to the name", Profile{StatedCountryCode: "EU", StatedCountry: "Iraq"}, kindStatedCountry, []string{"IQ"}},
		{"Arabic name", Profile{StatedCountry: "المملكة العربية السعودية"}, kindStatedCountry, []string{"SA"}},
		{"Oman or Amman", Profile{StatedCountry: "عمان"}, kindStatedCountry, []string{}},
		{"location city", Profile{Location: Place{CountryCode: "IQ", City: "Erbil"}}, kindStatedLocation, []string{"IQ/IQ-AR/Erbil"}},
		{"location name", Profile{Location: Place{Name: "Baghdad, Iraq"}}, kindStatedLocation, []string{"IQ/IQ-BG/Baghdad"}},
		{"location code only", Profile{Location: Place{CountryCode: "jo", Name: "Amman"}}, kindStatedLocation, []string{"JO"}},
		{"location disagrees", Profile{Location: Place{CountryCode: "TR", City: "Baghdad"}}, kindStatedLocation, []string{"IQ/IQ-BG/Baghdad", "TR"}},
		{"cue names count in an address", Profile{Location: Place{City: "الكوت"}}, kindStatedLocation, []string{"IQ/IQ-WA/Kut"}},
		{"address, most specific", Profile{Addresses: []string{"شارع الربيعي، زيونة، بغداد، العراق"}}, kindContactAddress, []string{"IQ/IQ-BG/Baghdad"}},
		{"address street", Profile{Addresses: []string{"شارع فلسطين، بغداد"}}, kindContactAddress, []string{"IQ/IQ-BG/Baghdad"}},
		{"address, no nationality", Profile{Addresses: []string{"المطعم العراقي"}}, kindContactAddress, []string{}},
		{"a quarter's name in its own city", Profile{Addresses: []string{"المنصور، شارع 14 رمضان"}}, kindContactAddress, []string{"IQ/IQ-BG/Baghdad"}},
		{"a quarter's name in another city", Profile{Addresses: []string{"البصرة، حي المنصور"}}, kindContactAddress, []string{"IQ/IQ-BA/Basra"}},
		{"a quarter's name in another country", Profile{Addresses: []string{"حي اليرموك، الرياض، السعودية"}}, kindContactAddress, []string{"SA"}},
		{"a quarter's name, another country's code", Profile{Location: Place{CountryCode: "SA", Name: "حي اليرموك"}}, kindStatedLocation, []string{"SA"}},
		{"branches in several governorates", Profile{Addresses: []string{"بغداد: الكرادة، البصرة: العشار، أربيل"}}, kindContactAddress, []string{"IQ"}},
		{"branches in one governorate", Profile{Addresses: []string{"بغداد: الكرادة، زيونة"}}, kindContactAddress, []string{"IQ/IQ-BG/Baghdad"}},
		{"a town beside its governorate's first city", Profile{Addresses: []string{"كربلاء - الهندية - شارع المحكمة"}}, kindContactAddress, []string{"IQ/IQ-KA/Hindiya"}},
		{"the town first", Profile{Location: Place{Name: "Zubair, Basra, Iraq"}}, kindStatedLocation, []string{"IQ/IQ-BA/Zubair"}},
		{"two addresses", Profile{Addresses: []string{"الكوت", "Dubai, UAE"}}, kindContactAddress, []string{"AE", "IQ/IQ-WA/Kut"}},
	}
	for _, c := range cases {
		if got := short(kinds(l.Stated(c.p), c.kind)); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func TestPhones(t *testing.T) {
	l := lists(t)
	cases := []struct {
		name string
		p    Profile
		want []string
	}{
		{"+964", Profile{Phones: []string{"+964 770 000 0000"}}, []string{"IQ"}},
		{"00964", Profile{Phones: []string{"00964-750-000-0000"}}, []string{"IQ"}},
		{"Arabic digits", Profile{Phones: []string{"٠٠٩٦٤٧٨٠٠٠٠٠٠٠٠"}}, []string{"IQ"}},
		// British mobile numbers look the same as Iraqi ones.
		{"a local number alone says nothing", Profile{Phones: []string{"0770 000 0000"}, Bio: "Plumber"}, []string{}},
		{"a local number and Arabic letters", Profile{Phones: []string{"0770 000 0000"}, DisplayName: "ورد"}, []string{"~IQ"}},
		{"a local number in the bio", Profile{Bio: "للحجز ٠٧٧٠-١٢٣-٤٥٦٧"}, []string{"~IQ"}},
		{"a local number in the name, Kurdish letters", Profile{DisplayName: "گوڵ 07501234567"}, []string{"~IQ"}},
		{"two local numbers", Profile{Bio: "حجز 07701234567 - 07801234567"}, []string{"~IQ"}},
		{"a local number in a WhatsApp link", Profile{Bio: "تواصل", Links: []Link{{URL: "https://wa.me/07701234567"}}}, []string{"~IQ"}},
		{"other countries' local numbers", Profile{Bio: "تواصل 0501234567 او 01001234567 او 0791234567"}, []string{}},
		{"a longer number", Profile{Bio: "رقم الطلب 077012345678901"}, []string{}},
		{"the country code without +", Profile{Phones: []string{"9647701234567"}}, []string{"IQ"}},
		{"the country code without +, in the bio", Profile{Bio: "WhatsApp 964 (0)770, 964 780 123 4567"}, []string{"IQ"}},
		{"the country code inside a longer number", Profile{Bio: "1239647701234567"}, []string{}},
		{"Baghdad's landlines", Profile{Phones: []string{"+964 1 717 1234"}}, []string{"IQ/IQ-BG"}},
		{"Basra's landlines", Profile{Phones: []string{"00964 40 312 345"}}, []string{"IQ/IQ-BA"}},
		{"a landline code not confirmed", Profile{Phones: []string{"+964 25 512 345"}}, []string{"IQ"}},
		{"too short", Profile{Phones: []string{"+964"}}, []string{}},
		{"Canada by number", Profile{Phones: []string{"+1 416 555 0100"}}, []string{"CA"}},
		{"US by number", Profile{Phones: []string{"+1 212 555 0100"}}, []string{"US"}},
		{"+1 needs a valid number", Profile{Phones: []string{"+1 000"}}, []string{}},
		{"UK", Profile{Phones: []string{"+44 7700 900123"}}, []string{"GB"}},
		{"in the bio", Profile{Bio: "للحجز واتساب: +971 50 000 0000"}, []string{"AE"}},
		{"bio, 00 inside a longer number", Profile{Bio: "السعر 1000964770000000"}, []string{}},
		{"bio, an age limit", Profile{Bio: "+18 فقط"}, []string{}},
		{"WhatsApp link", Profile{Links: []Link{{URL: "https://wa.me/9647700000000", Domain: "wa.me"}}}, []string{"IQ"}},
		{"WhatsApp in the bio", Profile{Bio: "api.whatsapp.com/send?phone=962790000000"}, []string{"JO"}},
		{"two countries' numbers", Profile{Phones: []string{"+964 770 000 0000", "+90 532 000 0000"}}, []string{"~IQ", "~TR"}},
		{"a local number and another country's", Profile{Bio: "حجز 07701234567 او +905320000000"}, []string{"~IQ", "~TR"}},
		{"one of them can't be told", Profile{Bio: "+7 000 000 0000, +998 90 123 45 67"}, []string{}},
		{"one number seen twice", Profile{Phones: []string{"+964 770 000 0000"}, Bio: "+9647700000000"}, []string{"IQ"}},
	}
	for _, c := range cases {
		if got := short(kinds(l.Stated(c.p), kindPhoneCode)); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func TestDomains(t *testing.T) {
	l := lists(t)
	links := []Link{
		{Domain: "example.iq"},
		{Domain: "shop.com.iq"}, // the same country once per domain
		{Domain: "foo.co.uk"},
		{Domain: "stream.tv"},
		{Domain: "example.krd"},
		{Domain: "example.com"},
		{Domain: "linktr.ee"},
		{Domain: "go.bit.ly"},
		{Domain: "facebook.com", TargetPlatform: "facebook"},
		{Domain: "example.de", TargetPlatform: "youtube"},
		{URL: "https://www.store.jo/x"},
		{URL: "not a url"},
		// Link services and big shops.
		{URL: "https://rb.gy/abc"},
		{URL: "https://pin.it/abc"},
		{Domain: "xy.de"},
		{Domain: "amazon.ae"},
		{Domain: "telegra.ph"},
		{Domain: "ab.iq"},
	}
	got := short(kinds(l.Stated(Profile{Links: links}), kindWebDomain))
	if want := []string{"GB", "IQ", "IQ", "IQ", "IQ", "JO"}; !slices.Equal(got, want) {
		t.Errorf("domains = %v, want %v", got, want)
	}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func TestDecide(t *testing.T) {
	stated := analysisv1.LocationBasis_LOCATION_BASIS_STATED
	unknown := analysisv1.LocationBasis_LOCATION_BASIS_UNKNOWN
	o := func(k analysisv1.LocationSignalKind, c string, more ...string) Observation {
		ob := Observation{Kind: k, Country: c}
		if len(more) > 0 {
			ob.Subdivision = more[0]
		}
		if len(more) > 1 {
			ob.City = more[1]
		}
		return ob
	}
	flag := func(k analysisv1.LocationSignalKind, c string) Observation {
		return Observation{Kind: k, Country: c, FlagLike: true}
	}
	cases := []struct {
		name          string
		obs           []Observation
		basis         analysisv1.LocationBasis
		country       string
		sub, city     string
		conf          float64
		signalWeights map[string]float64 // "KIND:COUNTRY" -> weight
	}{
		{"nothing", nil, unknown, "", "", "", 0, nil},
		{"a channel's own country", []Observation{o(kindStatedCountry, "IQ")}, stated, "IQ", "", "", 0.95, map[string]float64{"1:IQ": 1}},
		{"a lone flag in the bio", []Observation{flag(kindBio, "IQ")}, stated, "IQ", "", "", 0.57, nil},
		{"a lone flag in the name", []Observation{flag(kindName, "IQ")}, stated, "IQ", "", "", 0.475, nil},
		{"🇵🇸 alone", []Observation{flag(kindBio, "PS")}, unknown, "", "", "", 0, map[string]float64{"3:PS": 0}},
		{"🇵🇸 with a stated Palestine", []Observation{flag(kindBio, "PS"), o(kindBio, "PS")}, stated, "PS", "", "", 0.95 * 0.8, map[string]float64{"3:PS": 1}},
		{"a flag another signal contradicts", []Observation{o(kindBio, "IQ", "IQ-BG", "Baghdad"), flag(kindBio, "DE")}, stated, "IQ", "IQ-BG", "Baghdad", 0.76, map[string]float64{"3:IQ": 1, "3:DE": 0}},
		{"a mobile number written the local way", []Observation{flag(kindPhoneCode, "IQ")}, stated, "IQ", "", "", 0.57, nil},
		{"a local number against a stated country", []Observation{flag(kindPhoneCode, "IQ"), o(kindBio, "GB")}, stated, "GB", "", "", 0.76, map[string]float64{"3:GB": 1, "5:IQ": 0}},
		{"a landline's governorate", []Observation{o(kindPhoneCode, "IQ", "IQ-BA")}, stated, "IQ", "IQ-BA", "", 0.76, nil},
		{"a flag that agrees", []Observation{o(kindBio, "IQ", "IQ-BG", "Baghdad"), flag(kindBio, "IQ"), flag(kindName, "IQ")}, stated, "IQ", "IQ-BG", "Baghdad", 0.95, map[string]float64{"3:IQ": 0.8 / 1.3, "4:IQ": 0.5 / 1.3}},
		{"flags against each other", []Observation{flag(kindBio, "IQ"), flag(kindBio, "SA")}, unknown, "", "", "", 0, nil},
		{"a tie", []Observation{o(kindPhoneCode, "IQ"), o(kindPhoneCode, "AE")}, unknown, "", "", "", 0, map[string]float64{"5:IQ": 0.5, "5:AE": 0.5}},
		{"most weight wins", []Observation{o(kindStatedCountry, "IQ"), o(kindPhoneCode, "AE")}, stated, "IQ", "", "", 0.95 / 1.8, nil},
		{"a kind counts once per country", []Observation{o(kindPhoneCode, "AE"), o(kindPhoneCode, "AE"), o(kindPhoneCode, "AE"), o(kindStatedCountry, "IQ")}, stated, "IQ", "", "", 0.95 / 1.8, nil},
		{"two governorates tie", []Observation{o(kindBio, "IQ", "IQ-BG", "Baghdad"), o(kindBio, "IQ", "IQ-BA", "Basra")}, stated, "IQ", "", "", 0.76, nil},
		{"the address decides the governorate", []Observation{o(kindContactAddress, "IQ", "IQ-BG", "Baghdad"), o(kindBio, "IQ", "IQ-BA", "Basra")}, stated, "IQ", "IQ-BG", "Baghdad", 0.95, nil},
		{"the city within the governorate", []Observation{o(kindContactAddress, "IQ", "IQ-BG", "Baghdad"), o(kindName, "IQ", "IQ-BG", "Abu Ghraib"), o(kindBio, "IQ", "IQ-BG")}, stated, "IQ", "IQ-BG", "Baghdad", 0.95, nil},
		{"a governorate without a city", []Observation{o(kindBio, "IQ", "IQ-SD")}, stated, "IQ", "IQ-SD", "", 0.76, nil},
		{"another country's place doesn't place it", []Observation{o(kindStatedCountry, "TR"), o(kindStatedLocation, "TR"), o(kindBio, "IQ", "IQ-BG", "Baghdad")}, stated, "TR", "", "", 0.95 * 2 / 2.8, nil},
	}
	for _, c := range cases {
		r := Decide(c.obs)
		if r.Basis != c.basis || r.Country != c.country || r.Subdivision != c.sub || r.City != c.city || !near(r.Confidence, c.conf) {
			t.Errorf("%s: got %v %q %q %q %.4f, want %v %q %q %q %.4f", c.name, r.Basis, r.Country, r.Subdivision, r.City, r.Confidence, c.basis, c.country, c.sub, c.city, c.conf)
		}
		for key, w := range c.signalWeights {
			found := false
			for _, s := range r.Signals {
				if key == fmt.Sprintf("%d:%s", s.Kind, s.Country) {
					found = true
					if !near(s.Weight, w) {
						t.Errorf("%s: signal %s weight %.4f, want %.4f", c.name, key, s.Weight, w)
					}
				}
			}
			if !found {
				t.Errorf("%s: no signal %s in %+v", c.name, key, r.Signals)
			}
		}
	}
}

func TestDecideSignals(t *testing.T) {
	r := Decide([]Observation{
		{Kind: kindBio, Country: "IQ", Subdivision: "IQ-BG", City: "Baghdad"},
		{Kind: kindBio, Country: "IQ", FlagLike: true},
		{Kind: kindBio, Country: "IQ", Subdivision: "IQ-BG"},
		{Kind: kindPhoneCode, Country: "IQ"},
		{Kind: kindName, Country: "IQ", Subdivision: "IQ-BA"},
		{Kind: kindName, Country: "IQ", Subdivision: "IQ-BG"},
	})
	if len(r.Signals) != 3 {
		t.Fatalf("signals = %+v", r.Signals)
	}
	var sum float64
	for _, s := range r.Signals {
		sum += s.Weight
		switch s.Kind {
		case kindBio:
			if s.Count != 3 || s.Subdivision != "IQ-BG" {
				t.Errorf("bio signal %+v: want count 3, IQ-BG", s)
			}
		case kindName:
			if s.Count != 2 || s.Subdivision != "" {
				t.Errorf("name signal %+v: two governorates give none", s)
			}
		}
	}
	if !near(sum, 1) {
		t.Errorf("weights add up to %v", sum)
	}
	if r.Signals[0].Weight < r.Signals[1].Weight || r.Signals[1].Weight < r.Signals[2].Weight {
		t.Errorf("signals not heaviest first: %+v", r.Signals)
	}
	// Bio 0.8 + phone 0.8 for IQ-BG against name 0.7 for both: Baghdad.
	if r.Subdivision != "IQ-BG" || r.City != "Baghdad" {
		t.Errorf("place = %q %q", r.Subdivision, r.City)
	}
}

func TestStatedEndToEnd(t *testing.T) {
	l := lists(t)
	// An Iraqi page: its stated country, a Baghdad address, an Iraqi phone,
	// a .iq site and a flag in its name.
	page := Profile{
		DisplayName:       "مطعم الضيافة 🇮🇶",
		Bio:               "أطيب المشويات في الكرادة",
		StatedCountryCode: "IQ",
		Addresses:         []string{"الكرادة داخل، بغداد"},
		Phones:            []string{"+964 770 000 0000"},
		Links:             []Link{{Domain: "example.iq"}},
	}
	r := Decide(l.Stated(page))
	if r.Basis != analysisv1.LocationBasis_LOCATION_BASIS_STATED || r.Country != "IQ" || r.Subdivision != "IQ-BG" || r.City != "Baghdad" || !near(r.Confidence, 0.95) {
		t.Errorf("page: %+v", r)
	}
	// An Iraqi living in Germany: the German statement wins over the
	// nationality word and the flag.
	person := Profile{DisplayName: "علي 🇮🇶", Bio: "عراقي مقيم في المانيا"}
	r = Decide(l.Stated(person))
	if r.Country != "DE" {
		t.Errorf("person: %+v", r)
	}
	for _, c := range []struct {
		name string
		p    Profile
		want string
	}{
		// A country alone in a part of the bio beats flags and nationality words.
		{"lives in Germany", Profile{DisplayName: "علي العراقي 🇮🇶", Bio: "عراقي | المانيا"}, "DE"},
		{"the same in English", Profile{DisplayName: "Ali 🇮🇶", Bio: "Iraqi 🌹 Germany"}, "DE"},
		{"writes about Syria", Profile{DisplayName: "علي 🇮🇶", Bio: "صحفي عراقي يتابع اخبار سوريا"}, "IQ"},
		{"two countries", Profile{DisplayName: "علي 🇮🇶", Bio: "عراقي | المانيا | السويد"}, "IQ"},
		{"Palestine in solidarity", Profile{DisplayName: "علي 🇮🇶", Bio: "عراقي | Palestinian Territories"}, "IQ"},
		// The platform's country against numbers and web addresses.
		{"a number and a site abroad", Profile{StatedCountryCode: "IQ", Phones: []string{"+90 532 000 0000"}, Links: []Link{{Domain: "example.tr"}}}, "IQ"},
		{"a number, a site and a city", Profile{StatedCountryCode: "US", Bio: "بغداد", Phones: []string{"+964 770 000 0000"}, Links: []Link{{Domain: "example.iq"}}}, "IQ IQ-BG Baghdad"},
		// A channel's country in Arabic, its numbers and site in the next one.
		{"the platform in Arabic", Profile{StatedCountry: "كازاخستان", Phones: []string{"+998 90 123 45 67", "+990 90 123 45 67"}, Links: []Link{{URL: "https://example.uz"}}}, "KZ"},
		// Large cities abroad.
		{"living in a city", Profile{DisplayName: "علي العراقي 🇮🇶", Bio: "Iraqi\nLiving in Berlin 📍"}, "DE"},
		{"a pin after it", Profile{Bio: "Iraqi 🇮🇶\nEssen 📍\n1998"}, "DE"},
		{"alone in a part", Profile{DisplayName: "علي 🇮🇶", Bio: "عراقي | برلين"}, "DE"},
		{"alone, without a flag", Profile{Bio: "Photographer | Stockholm"}, "SE"},
		{"a club", Profile{DisplayName: "علي 🇮🇶", Bio: "عراقي | مانشستر"}, "IQ"},
		{"two cities", Profile{DisplayName: "علي 🇮🇶", Bio: "برلين | ستوكهولم"}, "IQ"},
		{"a shop called after one", Profile{DisplayName: "عطور باريس"}, ""},
		{"a mall called after one", Profile{Addresses: []string{"بغداد، زيونة، مجمع دبي"}}, "IQ IQ-BG Baghdad"},
		{"a town's campus", Profile{DisplayName: "جامعة الكوفة"}, "IQ IQ-NA"},
		{"a town beside the first city", Profile{Bio: "كربلاء / الهندية"}, "IQ IQ-KA Hindiya"},
	} {
		r := Decide(l.Stated(c.p))
		if got := strings.TrimSpace(r.Country + " " + r.Subdivision + " " + r.City); got != c.want {
			t.Errorf("%s: %q, want %q: %+v", c.name, got, c.want, r)
		}
	}
	// Nothing stated.
	if r := Decide(l.Stated(Profile{DisplayName: "علي", Bio: "الحمد لله"})); r.Basis != analysisv1.LocationBasis_LOCATION_BASIS_UNKNOWN || len(r.Signals) != 0 {
		t.Errorf("nothing stated: %+v", r)
	}
}

// TestEveryListedNameIsFound reads each name in both lists after a cue and
// checks it gives its own place: no name hidden by another, by the article
// rule or by normalisation.
func TestEveryListedNameIsFound(t *testing.T) {
	l := lists(t)
	var pf placesFile
	var cf countriesFile
	mustYAML(t, "analysis/places.yaml", &pf)
	mustYAML(t, "analysis/countries.yaml", &cf)
	never := set(cf.Never, textnorm.Normalize)
	has := func(obs []Observation, country, sub, city string) bool {
		for _, o := range obs {
			if o.Country == country && o.Subdivision == sub && o.City == city {
				return true
			}
		}
		return false
	}
	for _, g := range pf.Governorates {
		for _, n := range g.Governorate {
			if obs := l.Bio("من " + n); !has(obs, "IQ", g.Code, "") {
				t.Errorf("%q: %v, want %s", n, short(obs), g.Code)
			}
		}
		for _, c := range g.Cities {
			for _, n := range c.Names {
				obs := l.Bio("من " + n)
				// A district listed under two cities of one governorate
				// gives the first; the governorate is what must hold.
				ok := false
				for _, o := range obs {
					ok = ok || (o.Subdivision == g.Code && o.City != "")
				}
				if !ok {
					t.Errorf("%q: %v, want %s %s", n, short(obs), g.Code, c.City)
				}
			}
		}
	}
	for code, c := range cf.Countries {
		for _, n := range slices.Concat(c.Names, c.Nationality, c.Cities) {
			n = strings.TrimPrefix(n, "+")
			if never[textnorm.Normalize(n)] {
				continue
			}
			if obs := l.Bio("from " + n); !has(obs, code, "", "") {
				t.Errorf("%q: %v, want %s", n, short(obs), code)
			}
		}
	}
}

func mustYAML(t *testing.T, name string, v any) {
	t.Helper()
	b, err := configs.FS.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}

// BenchmarkName is the check run on every commenter's name at ingest.
func BenchmarkName(b *testing.B) {
	l, err := Default()
	if err != nil {
		b.Fatal(err)
	}
	names := []string{"علي حسين 🇮🇶", "Mohammed Al-Saadi", "ابو حيدر البصراوي", "Sara from Erbil", "حسين الكربلائي", "زهراء"}
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		l.Name(names[i%len(names)], "basra.news")
	}
}
