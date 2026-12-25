package media_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/protobuf/proto"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/media"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/speech"
)

// TestWorkerNoSpeechServerLosesNoTry: with no speech-to-text server
// reachable (down, or a new replica not ready yet), a video goes back to the
// queue for stt_retry_after without counting a try and isn't acknowledged;
// once a server answers, it is analysed with its transcript.
func TestWorkerNoSpeechServerLosesNoTry(t *testing.T) {
	video := testVideo(t)
	b, err := os.ReadFile(video)
	if err != nil {
		t.Fatal(err)
	}
	st, w, fp, objs := setupWith(t, func(c *config.Analysis) { c.Media.Video.STTRetryAfter = time.Hour })
	ctx := context.Background()
	objs["b/v"] = b
	if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{job("v", "video")}, "analysis"); err != nil {
		t.Fatal(err)
	}
	down := true
	fp.Transcribing = func(context.Context) error {
		if down {
			return fmt.Errorf("%w: dial tcp: connection refused", provider.ErrUnavailable)
		}
		return nil
	}
	for range 3 {
		if _, err := w.Once(ctx); err != nil {
			t.Fatal(err)
		}
		state, tries, in := due(t, st, "v")
		if state != "pending" || tries != 0 || in < 50*time.Minute {
			t.Fatalf("no server reachable: %s, %d tries, due in %v; want pending, no try, back in about an hour", state, tries, in)
		}
		if _, ok := acks(t, st)["v"]; ok {
			t.Fatal("a video waiting for a speech server was acknowledged")
		}
		if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET not_before = now() WHERE media_id = 'v'`); err != nil {
			t.Fatal(err)
		}
	}
	down = false
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	var transcript string
	if err := st.DB.QueryRow(ctx, `SELECT coalesce(transcript, '') FROM analysis.media_analyses WHERE media_id = 'v'`).Scan(&transcript); err != nil ||
		transcript == "" {
		t.Fatalf("transcript %q %v once a server answers", transcript, err)
	}
}

// TestWorkerShutdownLosesNoTry: a job cut by the worker's shutdown (its
// context ends mid-job) goes back to the queue at once, without losing a
// try and without an acknowledgement.
func TestWorkerShutdownLosesNoTry(t *testing.T) {
	video := testVideo(t)
	b, err := os.ReadFile(video)
	if err != nil {
		t.Fatal(err)
	}
	st, w, fp, objs := setupWith(t, nil)
	objs["b/v"] = b
	if _, err := st.InsertMediaJobs(context.Background(), []*core.MediaJob{job("v", "video")}, "analysis"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	fp.Transcribing = func(c context.Context) error {
		cancel() // the pod is stopping
		<-c.Done()
		return c.Err()
	}
	if _, err := w.Once(ctx); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	state, tries, in := due(t, st, "v")
	if state != "pending" || tries != 0 || in > time.Second {
		t.Fatalf("cut by a shutdown: %s, %d tries, due in %v; want pending, no try, due now", state, tries, in)
	}
	if _, ok := acks(t, st)["v"]; ok {
		t.Fatal("a job cut by a shutdown was acknowledged")
	}
}

// TestWorkerLastTryWithoutSpeech: while the speech-to-text server answers
// with an error (HTTP 500), a video fails and is tried again as usual; on
// its last allowed try its frames are analysed without a transcript
// (transcript_source "none") instead of the whole video failing, and the
// result passes the contract's checks.
func TestWorkerLastTryWithoutSpeech(t *testing.T) {
	video := testVideo(t)
	b, err := os.ReadFile(video)
	if err != nil {
		t.Fatal(err)
	}
	st, w, fp, objs := setupWith(t, func(c *config.Analysis) { c.Media.MaxTries = 2 })
	ctx := context.Background()
	objs["b/tt:media:v"] = b
	v := contractJob("tt:media:v", "content", "", 72*time.Hour)
	v.Kind = "video"
	if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{v}, "analysis"); err != nil {
		t.Fatal(err)
	}
	fp.Transcribing = func(context.Context) error {
		return fmt.Errorf("server sba-whisper: %w", &provider.Error{Status: 500, Retryable: true, Err: errors.New("Internal Server Error")})
	}
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if state, tries, in := due(t, st, "tt:media:v"); state != "pending" || tries != 1 || in <= 0 {
		t.Fatalf("first try: %s, %d tries, due in %v; want retried later", state, tries, in)
	}
	if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET not_before = now() WHERE media_id = 'tt:media:v'`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if state, _, _ := due(t, st, "tt:media:v"); state != "done" {
		t.Fatalf("last try: %s, want analysed from its frames", state)
	}
	var transcript, source string
	if err := st.DB.QueryRow(ctx, `SELECT coalesce(transcript, ''), coalesce(result->>'transcript_source', '') FROM analysis.media_analyses
		WHERE media_id = 'tt:media:v'`).Scan(&transcript, &source); err != nil {
		t.Fatal(err)
	}
	if transcript != "" || source != "none" {
		t.Fatalf("transcript %q from %q, want none", transcript, source)
	}
	var payload []byte
	if err := st.DB.QueryRow(ctx, `SELECT payload FROM analysis.outbox WHERE topic = 'analysis.media.v1' AND key = 'tt:media:v'`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	var m analysisv1.MediaAnalysis
	if err := proto.Unmarshal(payload, &m); err != nil {
		t.Fatal(err)
	}
	if m.TranscriptSource != "none" || m.Transcript != "" {
		t.Fatalf("published transcript %q from %q", m.Transcript, m.TranscriptSource)
	}
	if err := conformance.MediaAnalysis(&m, conformance.Options{Production: true}); err != nil {
		t.Fatalf("fails the contract's checks: %v", err)
	}
	// It is acknowledged as processed: the collector may delete the file.
	if !strings.Contains(fmt.Sprint(contractAcks(t, st)["tt:media:v"]), "PROCESSED") {
		t.Fatalf("acknowledgements %v, want PROCESSED", contractAcks(t, st)["tt:media:v"])
	}
}

// TestWorkerCutsARepeatingTranscript: what the speech model writes over and
// over is cut before it is stored and before it goes to the model; the
// result says so. With the limit at 0 the text stays as it came.
func TestWorkerCutsARepeatingTranscript(t *testing.T) {
	b, err := os.ReadFile(testVideo(t))
	if err != nil {
		t.Fatal(err)
	}
	loop := "هلا بيكم " + strings.Repeat("اشتركوا في القناة ", 40) + "مع السلامة"
	short := "هلا بيكم " + strings.Repeat("اشتركوا في القناة ", 4) + "… مع السلامة"
	for _, c := range []struct {
		limit int
		want  string
		cut   bool
	}{{4, short, true}, {0, loop, false}} {
		st, w, fp, objs := setupWith(t, func(a *config.Analysis) { a.Media.Video.STTMaxRepeats = c.limit })
		ctx := context.Background()
		objs["b/v"] = b
		fp.Speech = loop
		sent := ""
		fp.Fail = func(r provider.Request) error { sent = r.User; return nil }
		if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{job("v", "video")}, "analysis"); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Once(ctx); err != nil {
			t.Fatal(err)
		}
		var transcript string
		var cut int
		if err := st.DB.QueryRow(ctx, `SELECT coalesce(transcript, ''), coalesce((result->>'transcript_cut')::int, 0)
			FROM analysis.media_analyses WHERE media_id = 'v'`).Scan(&transcript, &cut); err != nil {
			t.Fatal(err)
		}
		if transcript != c.want || (cut > 0) != c.cut {
			t.Errorf("limit %d: %d characters cut, transcript %q", c.limit, cut, transcript)
		}
		if !strings.Contains(sent, c.want) {
			t.Errorf("limit %d: the model didn't get the stored transcript", c.limit)
		}
	}
}

// longVideo is a small video whose sound is a tone of the given length with
// a pause of half a second at 30 s.
func longVideo(t *testing.T, seconds int) []byte {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	p := filepath.Join(t.TempDir(), "long.mp4")
	out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", fmt.Sprintf("testsrc=duration=%d:size=160x90:rate=2", seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:duration=%d,volume=0:enable='between(t,30,30.5)'", seconds),
		"-shortest", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", p).CombinedOutput()
	if err != nil {
		t.Skipf("cannot generate a test video: %v %s", err, out)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestWorkerSendsSoundInPieces: with stt_split_seconds the speech model gets
// pieces, their texts are joined, and the stored result says how it was cut.
// At 0 (Whisper) it gets the sound exactly as extracted, once, and the
// result has nothing new in it.
func TestWorkerSendsSoundInPieces(t *testing.T) {
	b := longVideo(t, 50)
	for _, split := range []int{34, 0} {
		st, w, fp, objs := setupWith(t, func(a *config.Analysis) { a.Media.Video.STTSplitSeconds = split })
		ctx := context.Background()
		objs["b/v"] = b
		var heard [][]byte
		var names []string
		limits := 0
		fp.Hear = func(audio []byte, name string, limit int) (string, bool, error) {
			heard, names = append(heard, audio), append(names, name)
			limits += limit
			return []string{"هلا بيكم", "مع السلامة"}[len(heard)-1], len(heard) == 2, nil
		}
		sent := testutil.ToFloat64(ametrics.SpeechPieces.WithLabelValues("", "sent"))
		full := testutil.ToFloat64(ametrics.SpeechPieces.WithLabelValues("", "at_limit"))
		v := job("v", "video")
		v.DurationMS = 50000
		if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{v}, "analysis"); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Once(ctx); err != nil {
			t.Fatal(err)
		}
		var transcript, pieces string
		if err := st.DB.QueryRow(ctx, `SELECT coalesce(transcript, ''), coalesce(result->>'transcript_pieces', '')
			FROM analysis.media_analyses WHERE media_id = 'v'`).Scan(&transcript, &pieces); err != nil {
			t.Fatal(err)
		}
		if split > 0 {
			if transcript != "هلا بيكم مع السلامة" || pieces != `{"rule": "pause-1", "sent": 2, "at_limit": 1}` {
				t.Errorf("in pieces: %q %s", transcript, pieces)
			}
			if len(heard) != 2 || names[0] != "audio.wav" || limits != 2*speech.MaxTokens {
				t.Errorf("in pieces: %d calls, %v, limits %d", len(heard), names, limits)
			}
			if a, b := testutil.ToFloat64(ametrics.SpeechPieces.WithLabelValues("", "sent"))-sent,
				testutil.ToFloat64(ametrics.SpeechPieces.WithLabelValues("", "at_limit"))-full; a != 2 || b != 1 {
				t.Errorf("counted %v sent, %v at the limit", a, b)
			}
			continue
		}
		path := filepath.Join(t.TempDir(), "v.mp4")
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := media.ExtractFrames(ctx, "ffmpeg", path, t.TempDir(), 50000, 3, 320, w.Cfg.Video.MaxSeconds)
		if err != nil {
			t.Fatal(err)
		}
		if len(heard) != 1 || names[0] != "audio.mp3" || limits != 0 || !bytes.Equal(heard[0], f.Audio) || len(f.Audio) == 0 {
			t.Errorf("whole: %d calls, %v, limit %d, the sound as extracted: %v", len(heard), names, limits, len(heard) == 1 && bytes.Equal(heard[0], f.Audio))
		}
		if transcript != "هلا بيكم" || pieces != "" {
			t.Errorf("whole: %q %s", transcript, pieces)
		}
	}
}

// TestWorkerOnePieceFails: when the server fails on one piece, the whole try
// fails and comes back later; no transcript with a hole is stored.
func TestWorkerOnePieceFails(t *testing.T) {
	st, w, fp, objs := setupWith(t, func(a *config.Analysis) { a.Media.Video.STTSplitSeconds = 34 })
	ctx := context.Background()
	objs["b/v"] = longVideo(t, 50)
	calls := 0
	fp.Hear = func([]byte, string, int) (string, bool, error) {
		if calls++; calls == 2 {
			return "", false, &provider.Error{Status: 500, Retryable: true, Err: errors.New("Internal Server Error")}
		}
		return "كلام", false, nil
	}
	if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{job("v", "video")}, "analysis"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if state, tries, in := due(t, st, "v"); state != "pending" || tries != 1 || in <= 0 {
		t.Fatalf("%s, %d tries, due in %v; want tried again later", state, tries, in)
	}
	var stored int
	if err := st.DB.QueryRow(ctx, `SELECT count(*) FROM analysis.media_analyses`).Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("%d results stored %v", stored, err)
	}
	// The next try starts again from the first piece.
	if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET not_before = now()`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	var transcript string
	if err := st.DB.QueryRow(ctx, `SELECT coalesce(transcript, '') FROM analysis.media_analyses`).Scan(&transcript); err != nil || transcript != "كلام كلام" || calls != 4 {
		t.Fatalf("%q after %d calls %v", transcript, calls, err)
	}
}

// TestWorkerShutdownKeepsTheAnswer: an answer that came as the pod was
// told to stop is stored; asked again, it would be paid for twice.
func TestWorkerShutdownKeepsTheAnswer(t *testing.T) {
	st, w, fp, objs := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	objs["b/img"] = pngBytes(t, 200, 100)
	if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{job("img", "image")}, "analysis"); err != nil {
		t.Fatal(err)
	}
	fp.Media = func(provider.Request) string {
		cancel() // the pod is stopping
		return says("negative")
	}
	if n, err := w.Once(ctx); err != nil || n != 1 {
		t.Fatalf("%d jobs, %v", n, err)
	}
	var state string
	if err := st.DB.QueryRow(context.Background(), `SELECT state FROM analysis.media_jobs WHERE media_id = 'img'`).Scan(&state); err != nil || state != "done" {
		t.Fatalf("state %q, %v; want done", state, err)
	}
}
