// Package speech sends sound in pieces to speech models that hear only so
// much at a time: Cohere Transcribe 2.0 takes 35 seconds, and llama.cpp
// refuses more. Whisper cuts for itself and doesn't come here.
package speech

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os/exec"
	"strings"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
)

// Rule names the way sound is cut and prepared. It is stored with every
// transcript made so: a change here that can change a text needs a new name.
//
// pause-1 (measured on 22 December 2026, docs/analysis/evaluation.md):
//   - a piece is cut in the middle of the longest pause of its last 10
//     seconds, or, without a pause of 0.1 s, at the quietest 0.1 s there;
//   - a piece with nothing louder than silentDB isn't sent, nor is a last
//     piece too short for a word;
//   - noise of one step in 32,768 is added, far too quiet to hear: on
//     complete silence the small model otherwise writes until its memory is
//     full. Cohere's own code does the same, llama.cpp doesn't;
//   - at most MaxTokens of text a piece.
const Rule = "pause-1"

// MaxTokens limits a piece's text. Half a minute of fast speech takes about
// 200; a model that lost the thread would go on until its memory is full.
const MaxTokens = 600

const (
	rate     = 16000     // samples a second, as the models hear
	step     = rate / 50 // levels are measured over 20 ms
	search   = 10 * rate // where a cut is looked for: a piece's last 10 s
	shortest = rate / 5  // the models invent words for a few hundredths of a second
	silentDB = -55.0     // dBFS
)

// Transcribe turns audio, in any format ffmpeg reads, into text, in pieces
// of at most maxSeconds. If one piece fails, all of it fails: a transcript
// never has a hole that nothing shows.
func Transcribe(ctx context.Context, stt provider.Transcriber, ffmpeg string, audio []byte, language string, maxSeconds int) (string, core.TranscriptPieces, error) {
	n := core.TranscriptPieces{Rule: Rule}
	pt, ok := stt.(provider.PieceTranscriber)
	if !ok {
		return "", n, errors.New("speech: this speech-to-text provider doesn't take sound in pieces")
	}
	pcm, err := decode(ctx, ffmpeg, audio)
	if err != nil {
		return "", n, err
	}
	// The same noise for the same sound, so that a second try sends the same.
	noise := rand.New(rand.NewPCG(7, 7))
	var texts []string
	for _, c := range cuts(pcm, maxSeconds*rate) {
		p := pcm[c[0]:c[1]]
		if len(p) < shortest || silent(p) {
			n.Skipped++
			continue
		}
		text, full, err := pt.TranscribePiece(ctx, wav(p, noise), "audio.wav", language, MaxTokens)
		if err != nil {
			return "", n, fmt.Errorf("piece at %d s: %w", c[0]/rate, err)
		}
		n.Sent++
		if full {
			n.AtLimit++
		}
		if text = strings.TrimSpace(text); text != "" {
			texts = append(texts, text)
		}
	}
	return strings.Join(texts, " "), n, nil
}

// cuts gives the pieces' first and last sample, without a gap or an overlap.
func cuts(x []int16, most int) [][2]int {
	var out [][2]int
	from := 0
	for from+most < len(x) {
		start := from + most - search
		to := start + quietest(levels(x[start:from+most]))
		out = append(out, [2]int{from, to})
		from = to
	}
	if from < len(x) {
		out = append(out, [2]int{from, len(x)})
	}
	return out
}

// quietest gives the sample to cut at: the middle of the longest run of
// steps within 8 dB of the quietest one, or under -50 dBFS.
func quietest(l []float64) int {
	low := l[0]
	for _, v := range l {
		low = min(low, v)
	}
	pause := max(low+8, -50)
	best, at, run := 0, 0, 0
	for i, v := range l {
		if v > pause {
			run = 0
			continue
		}
		if run++; run > best {
			best, at = run, i+1-run
		}
	}
	if best >= 5 {
		return (at*2 + best) * step / 2
	}
	least := math.Inf(1)
	for i := 0; i+5 <= len(l); i++ {
		sum := 0.0
		for _, v := range l[i : i+5] {
			sum += math.Pow(10, v/10)
		}
		if sum < least {
			least, at = sum, i
		}
	}
	return at*step + 5*step/2
}

// levels gives the loudness of each whole step, in dBFS.
func levels(x []int16) []float64 {
	out := make([]float64, 0, len(x)/step)
	for ; len(x) >= step; x = x[step:] {
		sum := 0.0
		for _, v := range x[:step] {
			sum += float64(v) * float64(v)
		}
		out = append(out, 10*math.Log10(sum/step/(32768*32768)+1e-12))
	}
	return out
}

func silent(x []int16) bool {
	for _, v := range levels(x) {
		if v >= silentDB {
			return false
		}
	}
	return true
}

// wav wraps samples, with the noise added, in a WAV header (16-bit, mono).
func wav(x []int16, noise *rand.Rand) []byte {
	size := uint32(2 * len(x)) // #nosec G115 -- a piece is at most 35 seconds
	b := make([]byte, 0, 44+2*len(x))
	b = append(b, "RIFF"...)
	b = binary.LittleEndian.AppendUint32(b, 36+size)
	b = append(b, "WAVEfmt "...)
	b = binary.LittleEndian.AppendUint32(b, 16)
	b = binary.LittleEndian.AppendUint16(b, 1) // PCM
	b = binary.LittleEndian.AppendUint16(b, 1) // mono
	b = binary.LittleEndian.AppendUint32(b, rate)
	b = binary.LittleEndian.AppendUint32(b, 2*rate)
	b = binary.LittleEndian.AppendUint16(b, 2)
	b = binary.LittleEndian.AppendUint16(b, 16)
	b = append(b, "data"...)
	b = binary.LittleEndian.AppendUint32(b, size)
	for _, v := range x {
		s := min(max(int(v)+noise.IntN(3)-1, math.MinInt16), math.MaxInt16)
		b = binary.LittleEndian.AppendUint16(b, uint16(int16(s))) // #nosec G115 -- clamped above
	}
	return b
}

// decode gives the sound's samples, 16 kHz mono.
func decode(ctx context.Context, ffmpeg string, audio []byte) ([]int16, error) {
	// #nosec G204 -- ffmpeg path from config, fixed arguments
	cmd := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-threads", "2",
		"-i", "pipe:0", "-vn", "-ac", "1", "-ar", fmt.Sprint(rate), "-f", "s16le", "pipe:1")
	var out samples
	var stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(audio), &out, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("ffmpeg sound: %w: %.200s", err, strings.TrimSpace(stderr.String()))
	}
	return out.x, nil
}

// samples collects little-endian 16-bit samples as ffmpeg writes them, so a
// ten-minute sound is held once (19 MB) and not twice.
type samples struct {
	x    []int16
	half []byte // the first byte of a sample cut in two
}

func (s *samples) Write(b []byte) (int, error) {
	n := len(b)
	if len(s.half) == 1 && n > 0 {
		s.x = append(s.x, int16(uint16(s.half[0])|uint16(b[0])<<8)) // #nosec G115 -- the bits as they are
		s.half, b = nil, b[1:]
	}
	for ; len(b) >= 2; b = b[2:] {
		s.x = append(s.x, int16(binary.LittleEndian.Uint16(b))) // #nosec G115 -- the bits as they are
	}
	if len(b) == 1 {
		s.half = []byte{b[0]}
	}
	return n, nil
}
