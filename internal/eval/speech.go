package eval

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// Clip is one recording and what is said in it, typed by a person who
// hasn't seen a machine's version.
type Clip struct {
	ID string `json:"id"`
	// Audio is the sound file, next to the clips file or an absolute path,
	// cut as production cuts it (mono, 16 kHz).
	Audio string `json:"audio"`
	// Text is what is said; "" for a clip without speech (music, noise),
	// which counts only in the noise column.
	Text string `json:"text"`
	// Names are the brands, people and places said, as typed in Text.
	Names []string `json:"names,omitempty"`
	// Group splits the report (a city, a kind of video, a language).
	Group string `json:"group,omitempty"`
	// Seconds is the sound's length, for the speed column.
	Seconds float64 `json:"seconds,omitempty"`
}

// Transcript is one clip's answer from one speech-to-text server.
type Transcript struct {
	Clip      string `json:"clip"`
	System    string `json:"system"`
	Text      string `json:"text"`
	LatencyMS int64  `json:"latency_ms"`
	Error     string `json:"error,omitempty"`
}

// Transcribe sends every clip to one server and writes a Transcript each,
// failures included. dir is where the clips' relative audio paths start.
func Transcribe(ctx context.Context, clips []Clip, dir, system, language string, parallel int, stt provider.Transcriber, out *json.Encoder) (failed int, err error) {
	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		first error
	)
	work := make(chan Clip)
	for range max(parallel, 1) {
		wg.Go(func() {
			for c := range work {
				t := Transcript{Clip: c.ID, System: system}
				path := c.Audio
				if !filepath.IsAbs(path) {
					path = filepath.Join(dir, path)
				}
				audio, rerr := os.ReadFile(path) // #nosec G304 -- the operator's own clips
				if rerr == nil {
					start := time.Now()
					var terr error
					if t.Text, terr = stt.Transcribe(ctx, audio, filepath.Base(path), language); terr != nil {
						t.Error = terr.Error()
					}
					t.LatencyMS = time.Since(start).Milliseconds()
				}
				mu.Lock()
				switch {
				case rerr != nil:
					// A missing file is the operator's mistake, not the server's.
					if first == nil {
						first = fmt.Errorf("clip %s: %w", c.ID, rerr)
					}
				case ctx.Err() != nil:
				default:
					if t.Error != "" {
						failed++
					}
					if werr := out.Encode(t); werr != nil && first == nil {
						first = werr
					}
				}
				mu.Unlock()
			}
		})
	}
	for _, c := range clips {
		work <- c
	}
	close(work)
	wg.Wait()
	if first == nil {
		first = ctx.Err()
	}
	return failed, first
}

// SpeechScores is one server's result on the clips.
type SpeechScores struct {
	System string
	Clips  int // clips with speech
	Failed int // of them, without an answer: every word counts as missing
	// Missing are clips the server was never sent; they aren't scored.
	Missing int
	Words   int
	// WER is the word error rate: wrong, missing and added words over the
	// words said. It can pass 1 when a server repeats itself; WERCapped
	// counts at most every word of a clip as wrong.
	WER, WERCapped float64
	WERCI          [2]float64
	// CER is the same in characters: kinder to spelling, which dialect
	// doesn't fix.
	CER float64
	// Looped are clips where the server repeats a phrase that isn't
	// repeated in what is said.
	Looped int
	// Names said, and those written.
	Names, NamesFound int
	// Quiet are clips without speech, QuietWritten those where the server
	// wrote text all the same.
	Quiet, QuietWritten int
	// Speed is seconds of sound per second of waiting.
	Speed float64
	// Groups holds the word error rate of each clip group.
	Groups map[string]float64
	// clips holds each clip's wrong words and words said, by clip ID, for
	// SpeechDifferences.
	clips map[string][2]int
}

// ScoreSpeech scores every server's transcripts against the clips. Texts
// are compared after textnorm.Normalize, so the letters and marks people
// write differently (hamza, taa marbuta, vowel marks, digits) aren't errors.
// When a clip was sent twice, the last answer counts.
func ScoreSpeech(clips []Clip, ts []Transcript) []SpeechScores {
	bySystem := map[string]map[string]Transcript{}
	for _, t := range ts {
		if bySystem[t.System] == nil {
			bySystem[t.System] = map[string]Transcript{}
		}
		bySystem[t.System][t.Clip] = t
	}
	var out []SpeechScores
	for _, sys := range sortedKeys(bySystem) {
		s := SpeechScores{System: sys, Groups: map[string]float64{}, clips: map[string][2]int{}}
		var edits, words []int
		var capped, charEdits, chars int
		var sound, waited float64
		groupEdits, groupWords := map[string]int{}, map[string]int{}
		for _, c := range clips {
			t, ok := bySystem[sys][c.ID]
			if !ok {
				s.Missing++
				continue
			}
			if t.Error != "" {
				t.Text = ""
			}
			said, wrote := textnorm.Tokens(textnorm.Normalize(c.Text)), textnorm.Tokens(textnorm.Normalize(t.Text))
			if t.Error == "" && c.Seconds > 0 && t.LatencyMS > 0 {
				sound, waited = sound+c.Seconds, waited+float64(t.LatencyMS)/1000
			}
			if len(said) == 0 {
				s.Quiet++
				if len(wrote) > 0 {
					s.QuietWritten++
				}
				continue
			}
			s.Clips++
			if t.Error != "" {
				s.Failed++
			}
			e := distance(said, wrote)
			edits, words = append(edits, e), append(words, len(said))
			s.clips[c.ID] = [2]int{e, len(said)}
			capped += min(e, len(said))
			groupEdits[c.Group] += e
			groupWords[c.Group] += len(said)
			sc, wc := []rune(strings.Join(said, " ")), []rune(strings.Join(wrote, " "))
			charEdits += distance(sc, wc)
			chars += len(sc)
			// The scoring folds a letter written over and over, so that loop
			// is looked for in the text as it came.
			if r := repeats(wrote); r >= 4 && r > repeats(said)+1 ||
				textnorm.CutLetterLoops(t.Text) != t.Text && textnorm.CutLetterLoops(c.Text) == c.Text {
				s.Looped++
			}
			for _, n := range c.Names {
				name := textnorm.Tokens(textnorm.Normalize(n))
				if len(name) == 0 {
					continue
				}
				s.Names++
				if hasName(wrote, name) {
					s.NamesFound++
				}
			}
		}
		s.Words = sum(words)
		if s.Words > 0 {
			s.WER = float64(sum(edits)) / float64(s.Words)
			s.WERCapped = float64(capped) / float64(s.Words)
			s.WERCI = ratioCI(edits, words, 1000)
			s.CER = float64(charEdits) / float64(chars)
		}
		if waited > 0 {
			s.Speed = sound / waited
		}
		for g, n := range groupWords {
			s.Groups[g] = float64(groupEdits[g]) / float64(n)
		}
		out = append(out, s)
	}
	return out
}

// SpeechDifference is how two servers compare on the clips both were sent.
type SpeechDifference struct {
	Better, Worse string
	Clips         int
	// WER is how much higher Worse's word error rate is, and CI its 95%
	// interval.
	WER float64
	CI  [2]float64
}

// Real reports whether the interval leaves out zero.
func (d SpeechDifference) Real() bool { return d.CI[0] > 0 }

// SpeechDifferences compares every two servers clip by clip. That is fairer
// than looking at whether their own intervals overlap: those are wide
// because some clips are hard for every server, which says nothing about
// which one is better.
func SpeechDifferences(scores []SpeechScores) []SpeechDifference {
	var out []SpeechDifference
	for i, a := range scores {
		for _, b := range scores[i+1:] {
			var more, words []int
			for _, id := range sortedKeys(a.clips) {
				if x, y := a.clips[id], b.clips[id]; y[1] > 0 {
					more, words = append(more, y[0]-x[0]), append(words, x[1])
				}
			}
			if len(words) == 0 {
				continue
			}
			d := SpeechDifference{Better: a.System, Worse: b.System, Clips: len(words)}
			if sum(more) < 0 {
				d.Better, d.Worse = b.System, a.System
				for k := range more {
					more[k] = -more[k]
				}
			}
			d.WER, d.CI = float64(sum(more))/float64(sum(words)), ratioCI(more, words, 1000)
			out = append(out, d)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].WER > out[j].WER })
	return out
}

// hasName finds a name in a text, both as normalised words. An Arabic
// prefix on the name's first word is no error ("بزين", "للرافدين").
func hasName(text, name []string) bool {
	bare := strings.TrimPrefix(name[0], "ال")
	for i, w := range text {
		if len(text)-i < len(name) {
			break
		}
		if w != name[0] {
			if c := textnorm.StripClitic(w); c == "" || (c != name[0] && c != bare) {
				continue
			}
		}
		if startsWith(name[1:], text[i+1:]) {
			return true
		}
	}
	return false
}

// repeats is the most times in a row that a phrase of 1 to 8 words comes in
// xs: a speech model that loses the thread writes one over and over.
func repeats(xs []string) int {
	best := 0
	for n := 1; n <= 8; n++ {
		for i := 0; i+n <= len(xs); i++ {
			k := 1
			for j := i + n; j+n <= len(xs) && startsWith(xs[i:i+n], xs[j:j+n]); j += n {
				k++
			}
			best = max(best, k)
		}
	}
	return best
}

// startsWith reports whether b starts with a.
func startsWith(a, b []string) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func sum(xs []int) int {
	n := 0
	for _, x := range xs {
		n += x
	}
	return n
}

// distance is the least number of items to change, add or drop to turn a
// into b (Levenshtein).
func distance[T comparable](a, b []T) int {
	row := make([]int, len(b)+1)
	for j := range row {
		row[j] = j
	}
	for i := range a {
		diag := row[0]
		row[0] = i + 1
		for j := range b {
			cost := diag
			if a[i] != b[j] {
				cost++
			}
			diag = row[j+1]
			row[j+1] = min(cost, row[j+1]+1, row[j]+1)
		}
	}
	return row[len(b)]
}

// ratioCI is the 95% interval of sum(num)/sum(den) over n resamples of the
// clips (fixed seed, so reports are reproducible).
func ratioCI(num, den []int, n int) [2]float64 {
	r := rand.New(rand.NewPCG(42, 7))
	vals := make([]float64, n)
	for k := range vals {
		a, b := 0, 0
		for range num {
			j := r.IntN(len(num))
			a, b = a+num[j], b+den[j]
		}
		vals[k] = float64(a) / float64(b)
	}
	sort.Float64s(vals)
	return [2]float64{vals[int(0.025*float64(n))], vals[int(0.975*float64(n))]}
}

// WriteSpeechReport prints the comparison as Markdown tables.
func WriteSpeechReport(w io.Writer, scores []SpeechScores) {
	pct := func(x float64) string { return fmt.Sprintf("%.1f", 100*x) }
	of := func(a, b int) string {
		if b == 0 {
			return "–"
		}
		return fmt.Sprintf("%d of %d", a, b)
	}
	_, _ = fmt.Fprintln(w, "| Server | Clips | Failed | Not sent | Word errors % (95% CI) | Capped % | Character errors % | Names written | Looped | Text on clips without speech | Speed (× real time) |")
	_, _ = fmt.Fprintln(w, "|---|---|---|---|---|---|---|---|---|---|---|")
	groups := map[string]bool{}
	for _, s := range scores {
		speed := "–"
		if s.Speed > 0 {
			speed = fmt.Sprintf("%.1f", s.Speed)
		}
		_, _ = fmt.Fprintf(w, "| %s | %d | %d | %d | %s (%s–%s) | %s | %s | %s | %d | %s | %s |\n", s.System, s.Clips, s.Failed, s.Missing,
			pct(s.WER), pct(s.WERCI[0]), pct(s.WERCI[1]), pct(s.WERCapped), pct(s.CER), of(s.NamesFound, s.Names), s.Looped,
			of(s.QuietWritten, s.Quiet), speed)
		for g := range s.Groups {
			groups[g] = true
		}
	}
	if ds := SpeechDifferences(scores); len(ds) > 0 {
		_, _ = fmt.Fprintf(w, "\nThe same clips, two servers at a time:\n\n")
		_, _ = fmt.Fprintln(w, "| Fewer word errors | More word errors | Clips | Difference in points (95% CI) | Real |")
		_, _ = fmt.Fprintln(w, "|---|---|---|---|---|")
		for _, d := range ds {
			real := "no"
			if d.Real() {
				real = "yes"
			}
			_, _ = fmt.Fprintf(w, "| %s | %s | %d | %s (%s–%s) | %s |\n", d.Better, d.Worse, d.Clips, pct(d.WER), pct(d.CI[0]), pct(d.CI[1]), real)
		}
	}
	if len(groups) < 2 {
		return
	}
	names := sortedKeys(groups)
	_, _ = fmt.Fprintf(w, "\nWord errors %% by group:\n\n| Server |")
	for _, g := range names {
		if g == "" {
			g = "(none)"
		}
		_, _ = fmt.Fprintf(w, " %s |", g)
	}
	_, _ = fmt.Fprintf(w, "\n|---|%s\n", strings.Repeat("---|", len(names)))
	for _, s := range scores {
		_, _ = fmt.Fprintf(w, "| %s |", s.System)
		for _, g := range names {
			if v, ok := s.Groups[g]; ok {
				_, _ = fmt.Fprintf(w, " %s |", pct(v))
			} else {
				_, _ = fmt.Fprint(w, " – |")
			}
		}
		_, _ = fmt.Fprintln(w)
	}
}

// ReadLines reads a JSONL file of T.
func ReadLines[T any](path string) ([]T, error) {
	f, err := os.Open(path) // #nosec G304 -- operator-named file
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var out []T
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for line := 1; sc.Scan(); line++ {
		if len(strings.TrimSpace(sc.Text())) == 0 {
			continue
		}
		var x T
		if err := json.Unmarshal(sc.Bytes(), &x); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, line, err)
		}
		out = append(out, x)
	}
	return out, sc.Err()
}
