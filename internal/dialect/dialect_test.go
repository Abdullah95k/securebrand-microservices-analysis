package dialect

import (
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

// The texts here are made up for the tests: no collected content.

func TestLanguage(t *testing.T) {
	for _, c := range []struct {
		text, lang string
		arabizi    bool
	}{
		{"شلونك حبيبي شكو ماكو", Arabic, false},
		{"سڵاو چۆنی باشی", Sorani, false},
		{"ئەمە زۆر باشە", Sorani, false},
		{"این خیلی خوب است", Persian, false},
		{"shlonak 7abibi", Arabic, true},
		{"3ala rasi", Arabic, true},
		{"wallah kulish zain", Arabic, true},
		{"this is very good thanks", English, false},
		{"bu çok güzel teşekkürler", Turkish, false},
		{"spas heval, ez baş im", Kurmanji, false},
		{"Rojbaş hevalno, hûn çawa ne?", Kurmanji, false},
		{"Bi xêr hatî", Kurmanji, false},
		{"di nav de em hatin", Kurmanji, false},
		// English captions, not Kurmanji's "in"; a place isn't a language.
		{"Now in Baghdad", English, false},
		{"Made in Germany", English, false},
		{"iPhone 17 in Iraq, 24 min", English, false},
		{"Erbil Kurdistan", Other, false},
		{"24 min", Other, false},
		{"xyzzy plugh", Other, false},
		{"😂😂👍", "", false},
		{"https://example.com/a/b @someone #tag", "", false},
		{"حلو @user https://x.y/z", Arabic, false},
		{"0770 [phone]", "", false},
	} {
		lang, az := Language(c.text)
		if lang != c.lang || az != c.arabizi {
			t.Errorf("%q: %q arabizi %v, want %q %v", c.text, lang, az, c.lang, c.arabizi)
		}
	}
}

// synthetic makes n made-up sentences for each dialect from a few of its
// own words and some shared ones.
func synthetic(rng *rand.Rand, n int) []Example {
	own := map[string][]string{
		Iraqi:     {"شلون", "شكو", "ماكو", "هواية", "كلش", "اكو", "ليش", "هسه", "گاع", "چا", "عود", "زين"},
		Gulf:      {"وايد", "ابغى", "يبغى", "شخبارك", "عساك", "الحين", "حيل", "مب", "ودي", "يالغالي"},
		Levantine: {"كتير", "هيك", "شو", "بدي", "هلق", "منيح", "لسا", "كيفك", "تقبرني", "يلي"},
		Egyptian:  {"ازيك", "عايز", "كده", "اوي", "بتاع", "دلوقتي", "ايه", "مش", "خالص", "بقى"},
		MSA:       {"سوف", "لقد", "الذي", "التي", "ذلك", "حيث", "يجب", "إن", "كان", "قد"},
	}
	shared := []string{"من", "على", "في", "انا", "انت", "هو", "والله", "الحمد", "يا", "اليوم"}
	var out []Example
	for _, d := range []string{Iraqi, Gulf, Levantine, Egyptian, MSA} {
		for i := 0; i < n; i++ {
			var ws []string
			for j := 0; j < 3+rng.IntN(4); j++ {
				if rng.IntN(3) == 0 {
					ws = append(ws, shared[rng.IntN(len(shared))])
				} else {
					ws = append(ws, own[d][rng.IntN(len(own[d]))])
				}
			}
			out = append(out, Example{Text: strings.Join(ws, " "), Dialect: d})
		}
	}
	return out
}

func newTrainer(t testing.TB, maxN, minDF int) *Trainer {
	t.Helper()
	tr, err := NewTrainer(maxN, minDF, 16)
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func trained(t *testing.T) (*Model, []Example) {
	t.Helper()
	rng := rand.New(rand.NewPCG(1, 2))
	tr := newTrainer(t, 4, 3)
	for _, e := range synthetic(rng, 400) {
		if !tr.Add(e.Text, e.Dialect) {
			t.Fatalf("not counted: %q", e.Text)
		}
	}
	if tr.Add("hello", Iraqi) || tr.Add("شلون", "klingon") {
		t.Fatal("a text without Arabic letters, or an unknown dialect, was counted")
	}
	if d := tr.Docs(); len(d) != 5 || d[Iraqi] != 400 || d[OtherArabic] != 0 {
		t.Fatalf("docs %v", d)
	}
	m, err := tr.Model()
	if err != nil {
		t.Fatal(err)
	}
	return m, synthetic(rng, 100)
}

func TestModel(t *testing.T) {
	m, held := trained(t)
	if len(m.Classes) != 5 || m.Features() == 0 {
		t.Fatalf("classes %v, %d features", m.Classes, m.Features())
	}
	m.Calibrate(held)
	if m.Temperature == 1 {
		t.Logf("temperature stayed 1")
	}
	ev := m.Evaluate(held)
	if ev.Items != 500 || ev.Accuracy < 0.9 {
		t.Fatalf("held-out accuracy %.3f over %d", ev.Accuracy, ev.Items)
	}
	for _, c := range ev.Classes {
		if c.Support != 100 || c.Correct < 80 {
			t.Errorf("%s: %+v", c.Class, c)
		}
	}
	if len(ev.Thresholds) == 0 || ev.Thresholds[0].Coverage < 0.99 {
		t.Fatalf("thresholds %+v", ev.Thresholds)
	}
	for i := 1; i < len(ev.Thresholds); i++ {
		if ev.Thresholds[i].Coverage > ev.Thresholds[i-1].Coverage {
			t.Errorf("coverage grows with the threshold: %+v", ev.Thresholds)
		}
	}
	if d, _, ok := m.Predict("شلونك شكو ماكو هسه"); !ok || d != Iraqi {
		t.Errorf("Iraqi sentence: %q %v", d, ok)
	}
	if d, _, ok := m.Predict("ازيك عايز ايه دلوقتي"); !ok || d != Egyptian {
		t.Errorf("Egyptian sentence: %q %v", d, ok)
	}
	if _, _, ok := m.Predict("hello there"); ok {
		t.Error("a Latin text was classified")
	}

	// Encoded and decoded, it predicts the same.
	b, err := m.Encode()
	if err != nil {
		t.Fatal(err)
	}
	m2, err := Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	if m2.Features() != m.Features() || m2.Temperature != m.Temperature || strings.Join(m2.Classes, ",") != strings.Join(m.Classes, ",") {
		t.Fatalf("decoded %v %d %v", m2.Classes, m2.Features(), m2.Temperature)
	}
	for _, e := range held[:50] {
		d1, p1, _ := m.Predict(e.Text)
		d2, p2, _ := m2.Predict(e.Text)
		if d1 != d2 || p1 != p2 {
			t.Fatalf("%q: %s %v vs %s %v", e.Text, d1, p1, d2, p2)
		}
	}
	if _, err := Decode(b[:len(b)-3]); err == nil {
		t.Fatal("a cut model decoded")
	}
	if _, err := Decode([]byte{1}); err == nil {
		t.Fatal("garbage decoded")
	}
	// 4 bytes a bucket's hash and 4 a class.
	if want := m.Features() * 4 * (1 + len(m.Classes)); m.Bytes() != want || m2.Bytes() != want {
		t.Fatalf("bytes %d and %d, want %d", m.Bytes(), m2.Bytes(), want)
	}
	// Buckets out of order are refused: the first two swapped.
	hl := int(binary.LittleEndian.Uint32(b))
	step := 4 + 4*len(m.Classes)
	bad := append([]byte(nil), b...)
	first := bad[4+hl : 4+hl+step]
	second := bad[4+hl+step : 4+hl+2*step]
	tmp := append([]byte(nil), first...)
	copy(first, second)
	copy(second, tmp)
	if _, err := Decode(bad); err == nil || !strings.Contains(err.Error(), "out of order") {
		t.Fatalf("swapped buckets: %v", err)
	}
}

func TestDetector(t *testing.T) {
	m, held := trained(t)
	m.Calibrate(held)
	d := &Detector{Model: m, MinConfidence: 0.5}
	if l := d.Detect("شلونك شكو ماكو هسه"); l.Lang != Arabic || l.Dialect != Iraqi || l.Value() != Iraqi || l.Confidence < 0.5 {
		t.Fatalf("Iraqi: %+v", l)
	}
	if l := d.Detect("shlonak 7abibi"); l.Lang != Arabic || !l.Arabizi || l.Dialect != "" || l.Value() != Arabic {
		t.Fatalf("Arabizi: %+v", l)
	}
	if l := d.Detect("سڵاو چۆنی باشی"); l.Lang != Sorani || l.Dialect != "" || l.Value() != Sorani {
		t.Fatalf("Sorani: %+v", l)
	}
	sure := &Detector{Model: m, MinConfidence: 1.01}
	if l := sure.Detect("شلونك شكو ماكو هسه"); l.Dialect != "" || l.Confidence == 0 || l.Value() != Arabic {
		t.Fatalf("not sure enough: %+v", l)
	}
	if l := (&Detector{}).Detect("شلونك شكو ماكو هسه"); l.Lang != Arabic || l.Dialect != "" {
		t.Fatalf("no model: %+v", l)
	}
	if l := (*Detector)(nil).Detect("hello this is good"); l.Lang != English {
		t.Fatalf("nil detector: %+v", l)
	}
}

func TestTrainerNeedsTwoDialects(t *testing.T) {
	if _, err := NewTrainer(4, 3, 30); err == nil {
		t.Fatal("2^30 buckets allowed")
	}
	tr := newTrainer(t, 3, 1)
	tr.Add("شلون شكو", Iraqi)
	if _, err := tr.Model(); err == nil {
		t.Fatal("a model of one dialect")
	}
	tr.Add("ازيك عايز", Egyptian)
	tr.MinDF = 5
	if _, err := tr.Model(); err == nil {
		t.Fatal("a model with no n-gram kept")
	}
}

func BenchmarkDetect(b *testing.B) {
	rng := rand.New(rand.NewPCG(1, 2))
	tr := newTrainer(b, 4, 3)
	for _, e := range synthetic(rng, 400) {
		tr.Add(e.Text, e.Dialect)
	}
	m, _ := tr.Model()
	d := &Detector{Model: m, MinConfidence: 0.8}
	text := "والله شلونك حبيبي شكو ماكو اليوم هسه زين"
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		d.Detect(text)
	}
}

func TestRun(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	r, err := NewRun(4, 3, 16)
	if err != nil {
		t.Fatal(err)
	}
	ex := synthetic(rng, 600)
	for i, e := range ex {
		r.Add(fmt.Sprintf("fb:comment:%d", i), e.Text, e.Dialect)
	}
	// The same letters again (another ID, punctuation and an emoji added)
	// are dropped; so are texts without Arabic words or a known dialect.
	r.Add("fb:comment:x1", ex[0].Text+"!! 😂", ex[0].Dialect)
	r.Add("fb:comment:x2", "hello there", Iraqi)
	r.Add("fb:comment:x3", "شلون", "klingon")
	c := r.Counts()
	if c.Duplicates < 1 || c.NoLetters != 2 {
		t.Fatalf("counts %+v", c)
	}
	train := 0
	for _, n := range c.Train {
		train += n
	}
	if train+c.Calibrate+c.Test+c.Duplicates+c.NoLetters != len(ex)+3 {
		t.Fatalf("counts %+v don't add up to %d", c, len(ex)+3)
	}
	// About 5% each to calibration and test, the same for the same ID.
	if c.Calibrate < 60 || c.Calibrate > 240 || c.Test < 60 || c.Test > 240 {
		t.Fatalf("calibrate %d, test %d of %d", c.Calibrate, c.Test, len(ex))
	}
	sets := map[Set]bool{}
	for i := 0; i < 100; i++ {
		id := fmt.Sprintf("fb:comment:%d", i)
		if s := SetOf(id); s != SetOf(strings.Clone(id)) {
			t.Fatal("set not stable")
		} else {
			sets[s] = true
		}
	}
	if len(sets) != 3 {
		t.Fatalf("sets %v", sets)
	}
	m, ev, err := r.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if ev.Items != c.Test || ev.Accuracy < 0.9 || m.Features() == 0 {
		t.Fatalf("evaluation %+v", ev)
	}
}

func TestLetters(t *testing.T) {
	for text, want := range map[string]int{"": 0, "سلام 123 😂": 4, "#kurdistan https://x.y/abc @me ok": 2} {
		if n := Letters(text); n != want {
			t.Errorf("%q: %d letters, want %d", text, n, want)
		}
	}
}
