package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func words(s string) []string { return strings.Fields(s) }

func TestDistance(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{{"", "", 0}, {"a b c", "a b c", 0}, {"a b c", "", 3}, {"", "a b", 2}, {"a b c d", "a x c", 2}, {"a b", "b a", 2}, {"a b c", "z a b c", 1}} {
		if got := distance(words(c.a), words(c.b)); got != c.want {
			t.Errorf("distance(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestRepeatsAndNames(t *testing.T) {
	if got := repeats(words("x a b a b a b a b y")); got != 4 {
		t.Errorf("repeats = %d, want 4", got)
	}
	if got := repeats(words("a b c")); got != 1 {
		t.Errorf("repeats = %d, want 1", got)
	}
	for _, c := range []struct {
		text, name string
		want       bool
	}{
		{"رحت لشركه زين اليوم", "زين", true},
		{"مشترك بزين من سنه", "زين", true},
		{"هذا مصرف للرافدين", "الرافدين", true},
		{"صورت بغداد الجديده", "بغداد الجديده", true},
		{"صورت بغداد", "بغداد الجديده", false},
		{"واسم الشركه", "باسم", false},
		{"شبكه تعبانه", "زين", false},
	} {
		if got := hasName(words(c.text), words(c.name)); got != c.want {
			t.Errorf("hasName(%q, %q) = %v", c.text, c.name, got)
		}
	}
}

func TestScoreSpeech(t *testing.T) {
	clips := []Clip{
		{ID: "a", Text: "الإنترنت بطيئة من زين", Names: []string{"زين"}, Group: "baghdad", Seconds: 10},
		{ID: "b", Text: "شكراً لكم", Group: "basra", Seconds: 10},
		{ID: "quiet", Text: "", Seconds: 10},
		{ID: "later", Text: "بعد"},
	}
	ts := []Transcript{
		{Clip: "a", System: "good", Text: "wrong at first", LatencyMS: 1000},
		// Other spellings of the same words: no error.
		{Clip: "a", System: "good", Text: "الانترنت بطيئه من زين", LatencyMS: 1000},
		{Clip: "b", System: "good", Text: "شكرا", LatencyMS: 1000},
		{Clip: "quiet", System: "good", Text: "", LatencyMS: 500},
		{Clip: "a", System: "loops", Text: strings.Repeat("اشتركوا في القناة ", 6), LatencyMS: 20000},
		{Clip: "b", System: "loops", Error: "status 500", LatencyMS: 10},
		{Clip: "quiet", System: "loops", Text: "شكرا للمشاهدة", LatencyMS: 1000},
	}
	// One letter over and over is a loop too, though the scoring folds it.
	letters := ScoreSpeech(clips, []Transcript{{Clip: "b", System: "letters", Text: "شكرا لكم" + strings.Repeat("ا", 200)}})
	if len(letters) != 1 || letters[0].Looped != 1 {
		t.Errorf("a letter loop: %+v", letters)
	}
	got := ScoreSpeech(clips, ts)
	if len(got) != 2 || got[0].System != "good" || got[1].System != "loops" {
		t.Fatalf("systems: %+v", got)
	}
	g, l := got[0], got[1]
	if g.Clips != 2 || g.Words != 6 || g.Missing != 1 || g.Failed != 0 || !near(g.WER, 1.0/6) || g.NamesFound != 1 || g.Names != 1 ||
		g.Quiet != 1 || g.QuietWritten != 0 || g.Looped != 0 || !near(g.Speed, 30/2.5) {
		t.Errorf("good: %+v", g)
	}
	if !near(g.Groups["baghdad"], 0) || !near(g.Groups["basra"], 0.5) {
		t.Errorf("groups: %v", g.Groups)
	}
	// 18 words for 4 said, none right, and a failed clip's 2 words missing.
	if l.Failed != 1 || !near(l.WER, 20.0/6) || !near(l.WERCapped, 1) || l.Looped != 1 || l.QuietWritten != 1 || l.NamesFound != 0 {
		t.Errorf("loops: %+v", l)
	}
	var b bytes.Buffer
	WriteSpeechReport(&b, got)
	for _, want := range []string{"| good | 2 | 0 | 1 | 16.7 (", "1 of 1", "| basra |", "| loops | 2 | 1 |"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("report lacks %q:\n%s", want, b.String())
		}
	}
}

func TestSpeechDifferences(t *testing.T) {
	// Clips of very different difficulty: on each, steady writes one word in
	// ten wrong more than best does, and twin the same number.
	words := func(n int, w string) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = w
		}
		return out
	}
	var clips []Clip
	var ts []Transcript
	for i := range 20 {
		id, wrong := fmt.Sprint("c", i), i%10
		said := words(10, "كلمة")
		clips = append(clips, Clip{ID: id, Text: strings.Join(said, " ")})
		write := func(system string, bad int) {
			text := append(words(bad, "غلط"), said[bad:]...)
			ts = append(ts, Transcript{Clip: id, System: system, Text: strings.Join(text, " ")})
		}
		write("best", wrong)
		write("steady", wrong+1)
		// One word more on one half of the clips, one less on the other.
		write("twin", max(wrong+1-2*(i%2), 0))
	}
	ts = append(ts, Transcript{Clip: "c0", System: "short", Text: strings.Join(words(10, "كلمة"), " ")})
	scores := ScoreSpeech(clips, ts)
	got := map[string]SpeechDifference{}
	for _, d := range SpeechDifferences(scores) {
		got[d.Better+"<"+d.Worse] = d
	}
	if d := got["best<steady"]; !near(d.WER, 0.1) || !near(d.CI[0], 0.1) || !d.Real() || d.Clips != 20 {
		t.Errorf("best and steady: %+v", d)
	}
	d, ok := got["best<twin"]
	if !ok {
		d = got["twin<best"]
	}
	if d.Real() || d.Clips != 20 {
		t.Errorf("best and twin should be tied: %+v", d)
	}
	for _, name := range []string{"best<short", "short<best"} {
		if d, ok := got[name]; ok && d.Clips != 1 {
			t.Errorf("only the clip both were sent counts: %+v", d)
		}
	}
	// The two servers' own intervals overlap, and the report still says real.
	var b bytes.Buffer
	WriteSpeechReport(&b, scores)
	if !strings.Contains(b.String(), "| best | steady | 20 | 10.0 (10.0–10.0) | yes |") {
		t.Errorf("report:\n%s", b.String())
	}
}

type sttFunc func(audio []byte, name, lang string) (string, error)

func (f sttFunc) Transcribe(_ context.Context, audio []byte, name, lang string) (string, error) {
	return f(audio, name, lang)
}

func TestTranscribe(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"1.mp3", "2.mp3"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stt := sttFunc(func(audio []byte, name, lang string) (string, error) {
		if lang != "ar" || string(audio) != name {
			t.Errorf("sent %q as %q, language %q", audio, name, lang)
		}
		if name == "2.mp3" {
			return "", errors.New("busy")
		}
		return "نص", nil
	})
	var b bytes.Buffer
	clips := []Clip{{ID: "a", Audio: "1.mp3"}, {ID: "b", Audio: filepath.Join(dir, "2.mp3")}}
	failed, err := Transcribe(context.Background(), clips, dir, "s", "ar", 2, stt, json.NewEncoder(&b))
	if err != nil || failed != 1 || strings.Count(b.String(), "\n") != 2 || !strings.Contains(b.String(), `"error":"busy"`) {
		t.Errorf("failed %d, err %v:\n%s", failed, err, b.String())
	}
	if _, err := Transcribe(context.Background(), []Clip{{ID: "c", Audio: "none.mp3"}}, dir, "s", "ar", 1, stt, json.NewEncoder(&b)); err == nil {
		t.Error("a missing file must be an error")
	}
}
