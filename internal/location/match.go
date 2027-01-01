package location

import (
	"regexp"
	"slices"
	"strings"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// pinToken stands for 📍 after normalisation, which drops emoji.
const pinToken = "pinmark"

// pinAfter stands for a 📍 at the end of a line, which is the cue of the name
// before it: "Living in Berlin 📍". One with no word before it in its line is
// the next line's.
const pinAfter = "pinafter"

var pinAfterRe = regexp.MustCompile(`(?m)([\p{L}\p{N}][^\p{L}\p{N}\n📍]*)📍\x{FE0F}?[ \t]*$`)

// cueWords, when one of the two words before a name, say the name is where
// someone is: "من الكوت", "ساكن في الحلة", "based in Erbil", "📍 Kut".
var cueWords = normSet(
	"من", "في", "ساكن", "ساكنة", "سكن", "اسكن", "مقيم", "مقيمة", "عايش", "عايشة",
	"مواليد", "تولد", "مدينة", "محافظة", "قضاء", "ناحية", "اهل",
	"لە", "خەڵکی", "ji", "li",
	"from", "in", "based", "live", "living", "lives", "city", "province", "governorate", pinToken,
)

// addressWords are cues too. No person has checked them yet (SignCue).
var addressWords = normSet("فرع", "العنوان", "عنواننا", "موقعنا", "مقرنا", "ناونیشان", "لقی", "branch", "address", "located")

// kindsAfter are cues after a name: "Najaf Governorate", "Kufa city". No
// person has checked them yet either (SignCue).
var kindsAfter = normSet("governorate", "province", "city", "district", pinAfter)

// tradeWords beside some cities' names (trade in places.yaml) make the city
// out of a name that is otherwise a word or a prayer's: "جامعة الكوفة",
// "مطعم النجف", "Kut News". In Arabic the word comes first, in English and
// Kurdish on either side.
var tradeWords = normSet(
	"مطعم", "مطاعم", "كافيه", "كوفي", "مقهى", "صيدلية", "مستشفى", "عيادة", "مجمع", "مول", "معرض", "محلات", "متجر", "اسواق", "سوق",
	"جامعة", "كلية", "معهد", "مدرسة", "نادي", "ملعب", "بلدية", "مديرية", "مطار", "اخبار", "قناة", "اذاعة", "راديو", "شبكة",
	"وكالة", "حلويات", "مجوهرات", "عقارات", "سيارات", "شباب", "اهالي", "نقابة", "غرفة",
	"زانکۆی", "نەخۆشخانەی", "چێشتخانەی", "فڕۆکەخانەی",
	"restaurant", "cafe", "pharmacy", "hospital", "clinic", "university", "college", "mall", "market", "club", "news", "tv", "radio",
	"airport", "center", "centre",
)

// campusWords are trade words whose place often lies outside the town it is
// named after: they give the governorate only.
var campusWords = normSet("جامعة", "كلية", "معهد", "مطار", "زانکۆی", "فڕۆکەخانەی", "university", "college", "airport")

// thingWords beside a nationality word make it describe a thing the account
// writes about or sells, not the account: "أكلات عراقية", "Turkish clothes".
// In Arabic they come before it, in English after it, with at most one of
// middleWords between them: "امثال شعبية عراقية", "Iraqi street food".
var (
	middleWords = normSet(
		"شعبي", "شعبية", "قديم", "قديمة", "تراثي", "تراثية", "تقليدي", "تقليدية", "بيتي", "بيتية", "منزلية", "اصلي", "اصلية", "نسائية", "رجالية", "اطفال", "حديثة",
		"street", "traditional", "home", "homemade", "folk", "popular", "old", "authentic", "original", "pop", "classic", "modern",
	)
	thingWords = normSet(
		"اكل", "اكلة", "اكلات", "طبخ", "طبخة", "طبخات", "مطبخ", "وصفة", "وصفات", "طعام", "اطباق", "حلويات", "معجنات", "قهوة", "شاي",
		"امثال", "مثل", "حكم", "اقوال", "شعر", "اشعار", "قصائد", "قصيدة", "ابوذية", "دارمي", "قصص", "حكايات", "نكت", "نكات", "ميمز", "تحشيش",
		"اغاني", "اغنية", "موسيقى", "مقام", "مسلسل", "مسلسلات", "افلام", "فلم", "فيلم", "دراما", "لغة", "لهجة", "لهجات", "كلمات", "تراث", "فلكلور",
		"تاريخ", "ملابس", "ازياء", "فساتين", "عبايات", "احذية", "حقائب", "اقمشة", "بضاعة", "بضائع", "منتجات", "اجهزة", "اثاث", "ستائر", "سجاد",
		"عطور", "مكياج", "دولار",
	)
	thingsAfter = normSet(
		"food", "foods", "cuisine", "kitchen", "recipe", "recipes", "dish", "dishes", "cooking", "sweets", "coffee", "tea", "proverbs", "sayings", "quotes",
		"poetry", "poems", "music", "song", "songs", "maqam", "language", "dialect", "culture", "heritage", "folklore", "history", "stories",
		"jokes", "memes", "series", "drama", "movies", "films", "clothes", "clothing", "fashion", "abayas", "shoes", "bags", "fabrics", "products",
		"furniture", "carpets", "perfume", "perfumes", "makeup", "dollar", "dollars",
	)
)

// streetWords before a name make it a street, square or hotel, not where the
// account is: "شارع فلسطين" in Baghdad. English ones (streetsAfter) do so
// after it too: "Baghdad Street" in Damascus. An Arabic one after a name
// begins the next part of an address: "الكرادة، شارع 62". quarterWords do so
// only for a country ("حي فلسطين" is a quarter of Baghdad; "حي الكرادة" is
// still Karrada).
var (
	streetsAfter = normSet(
		"street", "st", "road", "rd", "avenue", "ave", "square", "sq", "blvd", "bridge", "hotel",
	)
	streetWords = normSet(
		"شارع", "ش", "طريق", "ساحة", "جسر", "فندق",
		"street", "st", "road", "rd", "avenue", "ave", "square", "sq", "blvd", "bridge", "hotel",
	)
	quarterWords = normSet("حي", "منطقة")
)

// madeWords before a country name ("صنع في الصين", "made in Turkey") make it
// a product's origin.
var madeWords = normSet("صنع", "صناعة", "منتجات", "منتج", "made", "product", "products")

// hit is one alias found in a text.
type hit struct {
	t *target
	// cued: a cue word or an attached ب came before it.
	cued bool
	// by is the unchecked rule that cued it; none when a checked one did.
	by Sign
	// beside: a word of business or "quarter" is beside it, a cue in a name.
	beside bool
	// campus: it gives the governorate, not the town.
	campus bool
	// thing: a nationality word that describes a thing.
	thing bool
	// from and to are its first token and the one after its last.
	from, to int
}

// sign is the rule by which an alias counts in a text of a kind.
func (h hit) sign(kind analysisv1.LocationSignalKind) Sign {
	switch {
	case h.t.added:
		return SignNewName
	case kind == kindContactAddress:
		return SignAddress
	case kind == kindStatedLocation:
		return SignLocation
	case kind == kindName:
		return SignName
	}
	return SignBio
}

// form is a token with some leading clitics taken off, and what was taken.
type form struct{ s, prefix string }

// forms lists a token's readings: itself, without one or two clitics
// ("وببغداد" -> "ببغداد" -> "بغداد"), and each of those without ال.
func forms(tok string) []form {
	fs := []form{{s: tok}}
	if s1 := textnorm.StripClitic(tok); s1 != "" {
		p1 := tok[:len(tok)-len(s1)]
		fs = append(fs, form{s1, p1})
		if s2 := textnorm.StripClitic(s1); s2 != "" {
			fs = append(fs, form{s2, p1 + s1[:len(s1)-len(s2)]})
		}
	}
	for _, f := range fs {
		if rest, ok := strings.CutPrefix(f.s, "ال"); ok && len([]rune(rest)) >= 2 {
			fs = append(fs, form{rest, f.prefix + "ال"})
		}
	}
	return fs
}

// hasArticle: the clitics taken off carried ال (ال, بال, وال, لل, ...).
func (f form) hasArticle() bool {
	return strings.HasSuffix(f.prefix, "ال") || strings.HasSuffix(f.prefix, "لل")
}

// attachedBa: the clitics taken off end in the preposition ب ("ببغداد",
// "بالحلة"), which is a cue.
func (f form) attachedBa() bool {
	return strings.HasSuffix(f.prefix, "ب") || strings.HasSuffix(f.prefix, "بال")
}

// scan finds the aliases in a raw text, longest first, skipping streets and
// products' origins. The text is not kept.
func (l *Lists) scan(raw string) []hit {
	if strings.Contains(raw, "📍") {
		raw = pinAfterRe.ReplaceAllString(raw, "$1 "+pinAfter+" ")
		raw = strings.ReplaceAll(raw, "📍", " "+pinToken+" ")
	}
	toks := textnorm.Tokens(textnorm.Normalize(raw))
	var hits []hit
	for i := 0; i < len(toks); {
		var best *target
		var bestForm form
		for _, f := range forms(toks[i]) {
			for _, t := range l.index[f.s] {
				if t.article && !f.hasArticle() {
					continue
				}
				if best != nil && len(t.rest) <= len(best.rest) {
					continue
				}
				if i+1+len(t.rest) > len(toks) || !equal(toks[i+1:i+1+len(t.rest)], t.rest) {
					continue
				}
				best, bestForm = t, f
			}
		}
		if best == nil {
			i++
			continue
		}
		end := i + 1 + len(best.rest)
		skip := in(streetWords, toks, i-1) || in(streetsAfter, toks, end) ||
			(best.role != rolePlace && (in(quarterWords, toks, i-1) || in(madeWords, toks, i-1) ||
				(in(madeWords, toks, i-2) && (in(cueWords, toks, i-1) || in(addressWords, toks, i-1)))))
		if !skip {
			h := hit{t: best, cued: bestForm.attachedBa() || cueBefore(cueWords, toks, i), from: i, to: end}
			trade := in(tradeWords, toks, i-1) || in(tradeWords, toks, end)
			h.beside = trade || in(quarterWords, toks, i-1)
			h.campus = in(campusWords, toks, i-1) || in(campusWords, toks, end)
			h.thing = best.role == roleNationality && (stem(thingWords, toks, i-1) || stem(middleWords, toks, i-1) && stem(thingWords, toks, i-2) ||
				in(thingsAfter, toks, end) || in(middleWords, toks, end) && in(thingsAfter, toks, end+1))
			switch {
			case h.cued:
			case cueBefore(addressWords, toks, i), in(kindsAfter, toks, end), len(best.rest) > 0 && in(kindsAfter, toks, end-1):
				h.cued, h.by = true, SignCue
			case best.trade && trade:
				h.cued, h.by = true, SignTrade
			}
			hits = append(hits, h)
		}
		i = end
	}
	return hits
}

// cueBefore: one of the two tokens before i is a cue word, possibly with an
// attached و ("ومن").
func cueBefore(cues map[string]bool, toks []string, i int) bool {
	for _, j := range []int{i - 1, i - 2} {
		if j < 0 {
			continue
		}
		if cues[toks[j]] {
			return true
		}
		if rest, ok := strings.CutPrefix(toks[j], "و"); ok && cues[rest] {
			return true
		}
	}
	return false
}

func in(words map[string]bool, toks []string, i int) bool {
	return i >= 0 && i < len(toks) && words[toks[i]]
}

// stem is in, for a word that may carry clitics or ال: "والأكلات".
func stem(words map[string]bool, toks []string, i int) bool {
	return i >= 0 && i < len(toks) && slices.ContainsFunc(forms(toks[i]), func(f form) bool { return words[f.s] })
}

func equal(a, b []string) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return len(a) == len(b)
}

func normSet(xs ...string) map[string]bool {
	return set(xs, textnorm.Normalize)
}
