package speech

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"math/rand/v2"
	"os/exec"
	"strings"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
)

// tone is speech for these tests: a steady tone, loud enough to count.
func tone(seconds float64) []int16 {
	x := make([]int16, int(seconds*rate))
	for i := range x {
		x[i] = int16(8000 * math.Sin(float64(i)*2*math.Pi*440/rate))
	}
	return x
}

func quiet(seconds float64) []int16 { return make([]int16, int(seconds*rate)) }

func join(parts ...[]int16) []int16 {
	var x []int16
	for _, p := range parts {
		x = append(x, p...)
	}
	return x
}

// file is x as a WAV file, without noise: what ffmpeg is given.
func file(x []int16) []byte {
	b := wav(x, rand.New(rand.NewPCG(1, 1)))
	for i, v := range x {
		binary.LittleEndian.PutUint16(b[44+2*i:], uint16(v))
	}
	return b
}

// ears is a speech model that notes each piece it hears.
type ears struct {
	heard [][]int16
	text  func(i int) (string, bool, error)
}

func (e *ears) Transcribe(context.Context, []byte, string, string) (string, error) {
	return "", errors.New("whole sound for a model that takes pieces")
}

func (e *ears) TranscribePiece(_ context.Context, audio []byte, name, lang string, most int) (string, bool, error) {
	if name != "audio.wav" || lang != "ar" || most != MaxTokens || !bytes.HasPrefix(audio, []byte("RIFF")) || len(audio) < 44 {
		return "", false, errors.New("not a piece as agreed")
	}
	x := make([]int16, (len(audio)-44)/2)
	for i := range x {
		x[i] = int16(binary.LittleEndian.Uint16(audio[44+2*i:]))
	}
	e.heard = append(e.heard, x)
	if e.text == nil {
		return string(rune('a' + len(e.heard) - 1)), false, nil
	}
	return e.text(len(e.heard) - 1)
}

func ffmpeg(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	return p
}

func run(t *testing.T, x []int16, e *ears) (string, core.TranscriptPieces) {
	t.Helper()
	text, n, err := Transcribe(context.Background(), e, ffmpeg(t), file(x), "ar", 34)
	if err != nil {
		t.Fatal(err)
	}
	if n.Rule != Rule || n.Sent != len(e.heard) {
		t.Fatalf("%+v, %d pieces heard", n, len(e.heard))
	}
	return text, n
}

// Every sample is in exactly one piece, in order, and the cuts are in the
// pauses: no word is lost, doubled or cut in two.
func TestCutsInThePauses(t *testing.T) {
	// Speech with a pause of 0.6 s at 30 s, a shorter one at 33 s and one of
	// 0.4 s at 57 s.
	x := join(tone(30), quiet(.6), tone(2.4), quiet(.2), tone(23.8), quiet(.4), tone(12.6))
	e := &ears{}
	text, n := run(t, x, e)
	if text != "a b c" || n.Sent != 3 || n.Skipped != 0 || n.AtLimit != 0 {
		t.Fatalf("%q %+v", text, n)
	}
	if got := join(e.heard...); len(got) != len(x) {
		t.Fatalf("%d samples heard of %d", len(got), len(x))
	} else {
		for i := range x {
			if d := int(got[i]) - int(x[i]); d < -1 || d > 1 {
				t.Fatalf("sample %d: %d, want %d with noise of one step at most", i, got[i], x[i])
			}
		}
	}
	at := 0
	for i, want := range []float64{30.3, 57.2} {
		at += len(e.heard[i])
		if s := float64(at) / rate; math.Abs(s-want) > .03 {
			t.Errorf("cut %d at %.2f s, want the middle of the pause, %.2f", i, s, want)
		}
	}
	for i, p := range e.heard {
		if len(p) > 34*rate {
			t.Errorf("piece %d: %d samples, over 34 s", i, len(p))
		}
	}
}

// Without a pause of 0.1 s the cut is at the quietest tenth of a second,
// and still no sample is lost.
func TestNoPauseInTheLastTenSeconds(t *testing.T) {
	x := tone(60)
	for i := 31 * rate; i < 31*rate+3*step; i++ {
		x[i] /= 8 // 18 dB quieter, but for 0.06 s only
	}
	e := &ears{}
	run(t, x, e)
	if s := float64(len(e.heard[0])) / rate; math.Abs(s-31.03) > .05 {
		t.Fatalf("cut at %.2f s, want at the quietest place, about 31.03", s)
	}
	if len(e.heard) != 2 || len(e.heard[0])+len(e.heard[1]) != len(x) {
		t.Fatalf("%d pieces", len(e.heard))
	}
}

// Complete silence is never sent: the small model writes thousands of words
// on it. Silent pieces between speech are left out and counted.
func TestSilenceIsNotSent(t *testing.T) {
	e := &ears{}
	if text, n := run(t, quiet(70), e); text != "" || n.Sent != 0 || n.Skipped != 3 {
		t.Fatalf("silence: %q %+v", text, n)
	}
	e = &ears{}
	if text, n := run(t, join(tone(20), quiet(60), tone(10)), e); text != "a b" || n.Sent != 2 || n.Skipped != 1 {
		t.Fatalf("speech, silence, speech: %q %+v", text, n)
	}
	// What is sent always carries the noise, also where it is silent.
	e = &ears{}
	run(t, join(tone(5), quiet(20)), e)
	other := 0
	for _, v := range e.heard[0][6*rate:] {
		if v < -1 || v > 1 {
			t.Fatalf("noise of %d steps", v)
		}
		if v != 0 {
			other++
		}
	}
	if other < 10*rate/2 {
		t.Fatalf("%d noisy samples of %d", other, 19*rate)
	}
}

// Just under the limit is one piece, just over it two; a rest too short for
// a word isn't sent.
func TestAroundTheLimit(t *testing.T) {
	for _, c := range []struct {
		name          string
		x             []int16
		sent, skipped int
	}{
		{"33.9 s", tone(33.9), 1, 0},
		{"34 s", tone(34), 1, 0},
		{"34.1 s", tone(34.1), 2, 0},
		{"a rest of 0.1 s", join(tone(33.8), quiet(.2), tone(.05)), 1, 1},
		{"half a second", tone(.5), 1, 0},
		{"no sound at all", nil, 0, 0},
	} {
		e := &ears{}
		if _, n := run(t, c.x, e); n.Sent != c.sent || n.Skipped != c.skipped {
			t.Errorf("%s: %+v, want %d sent, %d skipped", c.name, n, c.sent, c.skipped)
		}
	}
}

// One failing piece fails the whole transcript, with the provider's error.
func TestOnePieceFails(t *testing.T) {
	e := &ears{text: func(i int) (string, bool, error) {
		if i == 1 {
			return "", false, &provider.Error{Status: 500, Retryable: true, Err: errors.New("broken")}
		}
		return "words", false, nil
	}}
	text, _, err := Transcribe(context.Background(), e, ffmpeg(t), file(tone(90)), "ar", 34)
	var pe *provider.Error
	if text != "" || !errors.As(err, &pe) || pe.Status != 500 || len(e.heard) != 2 {
		t.Fatalf("%q %v after %d pieces; want nothing, the server's error, after 2", text, err, len(e.heard))
	}
}

func TestTextLimitAndEmptyTexts(t *testing.T) {
	e := &ears{text: func(i int) (string, bool, error) {
		return []string{" one ", "", "three"}[i], i == 2, nil
	}}
	if text, n := run(t, tone(80), e); text != "one three" || n.Sent != 3 || n.AtLimit != 1 {
		t.Fatalf("%q %+v", text, n)
	}
}

func TestBadSoundAndProvider(t *testing.T) {
	if _, _, err := Transcribe(context.Background(), &ears{}, ffmpeg(t), []byte("no sound"), "ar", 34); err == nil || !strings.Contains(err.Error(), "ffmpeg") {
		t.Errorf("not a sound file: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := Transcribe(ctx, &ears{}, ffmpeg(t), file(tone(1)), "ar", 34); !errors.Is(err, context.Canceled) {
		t.Errorf("stopped: %v", err)
	}
	var whole wholeOnly
	if _, _, err := Transcribe(context.Background(), whole, ffmpeg(t), file(tone(1)), "ar", 34); err == nil {
		t.Error("a provider without pieces accepted")
	}
}

type wholeOnly struct{}

func (wholeOnly) Transcribe(context.Context, []byte, string, string) (string, error) { return "", nil }

// ffmpeg may write half a sample at a time.
func TestSamplesInOddParts(t *testing.T) {
	var s samples
	for _, b := range [][]byte{{1}, {2, 3}, {}, {4, 0xff, 0xff, 9}} {
		if n, err := s.Write(b); n != len(b) || err != nil {
			t.Fatal(n, err)
		}
	}
	if len(s.x) != 3 || s.x[0] != 0x0201 || s.x[1] != 0x0403 || s.x[2] != -1 {
		t.Fatalf("%v", s.x)
	}
}

// Speech is loud and falls silent between words; music or a crowd behind it
// fills those pauses.
func TestLoudBackground(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	var words []int16
	for range 20 {
		words = append(words, join(tone(0.7), quiet(0.3))...)
	}
	r := rand.New(rand.NewPCG(3, 3))
	behind := func(level float64) []int16 {
		x := make([]int16, len(words))
		for i, v := range words {
			x[i] = v + int16(r.NormFloat64()*level)
		}
		return x
	}
	for name, c := range map[string]struct {
		sound []int16
		want  bool
	}{"nothing behind it": {behind(30), false}, "loud behind it": {behind(1500), true}, "no sound": {nil, false}} {
		if got, err := LoudBackground(context.Background(), "ffmpeg", file(c.sound)); err != nil || got != c.want {
			t.Errorf("%s: %v %v", name, got, err)
		}
	}
	if _, err := LoudBackground(context.Background(), "ffmpeg", []byte("not a sound")); err == nil {
		t.Error("a broken file has a background")
	}
}
