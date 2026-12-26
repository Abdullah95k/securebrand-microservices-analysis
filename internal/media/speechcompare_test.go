package media_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/media"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/fake"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

const newSpeech = "own/new-speech"

// speechWorker is a worker whose videos a second speech model hears too.
func speechWorker(t *testing.T, edit func(*config.SpeechCompareConfig)) (st *store.Store, w *media.Worker, today, second *fake.Provider, objs objects) {
	t.Helper()
	st, w, today, objs = setupWith(t, func(a *config.Analysis) {
		a.Providers["fake"] = config.Provider{TranscribeModel: "today-speech"}
		a.Providers["new"] = config.Provider{Kind: "openai_compat", BaseURL: "http://new:8000/v1", TranscribeModel: newSpeech}
		a.Media.Video.Compare = config.SpeechCompareConfig{Enabled: true, Provider: "new", Videos: 30, PerAccount: 2, StopAfter: 72 * time.Hour, Timeout: time.Minute}
		if edit != nil {
			edit(&a.Media.Video.Compare)
		}
	})
	today.Speech = "الشبكة مقطوعة من الصبح"
	second = fake.New("new")
	second.Speech = "الشبكة مقطوعة من الصبح والله"
	w.P.Providers.Add("new", second, false, 0)
	return st, w, today, second, objs
}

// clip makes a video of the given length, each of another tone so that no
// two are the same file. steady: its sound never pauses.
func clip(t *testing.T, seconds, tone int, steady bool) []byte {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	sound := fmt.Sprintf("aevalsrc='0.4*sin(2*PI*%d*t)*lt(mod(t,1),0.7)':d=%d:s=16000", 300+10*tone, seconds)
	if steady {
		sound = fmt.Sprintf("aevalsrc='0.4*sin(2*PI*%d*t)':d=%d:s=16000", 300+10*tone, seconds)
	}
	p := filepath.Join(t.TempDir(), "clip.mp4")
	if out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", fmt.Sprintf("testsrc=duration=%d:size=160x90:rate=1", seconds),
		"-f", "lavfi", "-i", sound, "-shortest", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-c:a", "aac", p).CombinedOutput(); err != nil {
		t.Skipf("cannot generate a test video: %v %s", err, out)
	}
	b, err := os.ReadFile(p) // #nosec G304 -- our own file
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// watch has the worker analyse one video of an account, and waits for the
// second model.
func watch(t *testing.T, st *store.Store, w *media.Worker, objs objects, id, account string, file []byte) {
	t.Helper()
	j := job(id, "video")
	j.SourceID, j.OwnerContentID = account, "fb:post:"+id
	objs["b/"+id] = file
	if _, err := st.InsertMediaJobs(context.Background(), []*core.MediaJob{j}, "analysis"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	w.WaitCompared()
}

func heardBoth(t *testing.T, st *store.Store) []store.SpeechComparison {
	t.Helper()
	cs, err := st.SpeechComparisons(context.Background(), newSpeech)
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

func TestSecondSpeechModelHearsTheSameVideo(t *testing.T) {
	var st *store.Store
	st, w, today, second, objs := speechWorker(t, nil)
	second.Hear = func(audio []byte, _ string, _ int) (string, bool, error) {
		// The video's own result is stored, and its file let go, before.
		var text string
		if err := st.DB.QueryRow(context.Background(), `SELECT a.transcript FROM analysis.media_analyses a JOIN analysis.media_jobs j USING (media_id)
			WHERE a.media_id = '1' AND j.state = 'done'`).Scan(&text); err != nil || text != today.Speech {
			t.Errorf("before the second model: %q %v", text, err)
		}
		if len(audio) == 0 {
			t.Error("no sound")
		}
		return second.Speech, false, nil
	}
	watch(t, st, w, objs, "1", "fb:page:1", clip(t, 6, 1, false))
	cs := heardBoth(t, st)
	if len(cs) != 1 {
		t.Fatalf("%d comparisons", len(cs))
	}
	c := cs[0]
	if c.Outcome != store.SpeechOK || c.Place != 1 || c.Text != second.Speech || c.Reference != today.Speech || c.ReferenceModel != "today-speech" ||
		c.Seconds < 5 || c.Seconds > 7 || c.LoudBackground || c.Owner != "fb:post:1" || c.Account != "fb:page:1" || c.Pieces != nil {
		t.Fatalf("%+v", c)
	}
	// It goes with the video's analysis, and its number isn't given again.
	if _, err := st.DB.Exec(context.Background(), `DELETE FROM analysis.media_analyses WHERE media_id = '1'`); err != nil {
		t.Fatal(err)
	}
	if n := len(heardBoth(t, st)); n != 0 {
		t.Fatalf("%d left after the analysis went", n)
	}
	second.Hear = nil
	watch(t, st, w, objs, "2", "fb:page:1", clip(t, 6, 2, true))
	if cs = heardBoth(t, st); len(cs) != 1 || cs[0].Place != 2 || !cs[0].LoudBackground {
		t.Fatalf("%+v", cs)
	}
}

func TestSecondSpeechModelIsOffByDefault(t *testing.T) {
	st, w, _, _, objs := speechWorker(t, func(c *config.SpeechCompareConfig) { c.Enabled = false })
	watch(t, st, w, objs, "1", "fb:page:1", clip(t, 6, 1, false))
	runs, err := st.SpeechRuns(context.Background())
	if err != nil || len(runs) != 0 || len(heardBoth(t, st)) != 0 {
		t.Fatalf("%v %v", runs, err)
	}
}

// Two videos an account; the last places wait for longer ones and for loud
// backgrounds; all done, no more.
func TestWhichVideosTheSecondSpeechModelHears(t *testing.T) {
	// 8 of 30, so of 8 videos 2 long ones and 2 with a loud background.
	st, w, _, _, objs := speechWorker(t, func(c *config.SpeechCompareConfig) { c.Videos = 8 })
	short, long := func(n int) []byte { return clip(t, 4, n, false) }, func(n int) []byte { return clip(t, 65, n, false) }
	for i, v := range []struct {
		account string
		file    []byte
		done    int
	}{
		{"fb:page:1", short(1), 1}, {"fb:page:1", short(2), 2}, {"fb:page:1", short(3), 2}, // the third of its account
		{"fb:page:2", short(4), 3}, {"fb:page:2", short(5), 4},
		{"fb:page:3", short(6), 4},                             // four places left, all kept for the others
		{"fb:page:4", clip(t, 65, 7, true), 5},                 // both at once: one of each kind is missing now, of three places
		{"fb:page:5", short(8), 6},                             // so one more short one fits
		{"fb:page:6", clip(t, 200, 9, true), 6},                // too long to listen to
		{"fb:page:7", long(10), 7}, {"fb:page:8", long(11), 7}, // enough long ones: the last is for a loud one
		{"fb:page:9", clip(t, 4, 12, true), 8}, {"fb:page:10", clip(t, 65, 13, true), 8},
	} {
		watch(t, st, w, objs, fmt.Sprint(i+1), v.account, v.file)
		if n := len(heardBoth(t, st)); n != v.done {
			t.Fatalf("after video %d: %d compared, want %d", i+1, n, v.done)
		}
	}
}

// With per_account at 3 a comparison that runs already takes a third video of
// an account, and no fourth.
func TestMoreVideosOfAnAccount(t *testing.T) {
	st, w, _, _, objs := speechWorker(t, nil)
	for i, want := range []int{1, 2, 2} {
		watch(t, st, w, objs, fmt.Sprint(i+1), "fb:page:1", clip(t, 4, i+1, false))
		if n := len(heardBoth(t, st)); n != want {
			t.Fatalf("after video %d: %d compared, want %d", i+1, n, want)
		}
	}
	w.Cfg.Video.Compare.PerAccount = 3
	for i, want := range []int{3, 3} {
		watch(t, st, w, objs, fmt.Sprint(i+4), "fb:page:1", clip(t, 4, i+4, false))
		if n := len(heardBoth(t, st)); n != want {
			t.Fatalf("with 3 an account, after video %d: %d compared, want %d", i+4, n, want)
		}
	}
}

func TestTheSpeechComparisonEndsAndWaits(t *testing.T) {
	ctx := context.Background()
	st, w, today, second, objs := speechWorker(t, nil)
	asked := 0
	second.Hear = func([]byte, string, int) (string, bool, error) { asked++; return "نص", false, nil }
	// New posts' videos wait for today's model: the second one isn't asked,
	// and the time doesn't run.
	var waiting []*core.MediaJob
	for i := range media.SpeechWaiting + 1 {
		waiting = append(waiting, job(fmt.Sprintf("w%d", i), "reel"))
	}
	if _, err := st.InsertMediaJobs(ctx, waiting, "analysis"); err != nil {
		t.Fatal(err)
	}
	hold := func(on bool) {
		if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET not_before = CASE WHEN $1 THEN now() + interval '1 second' ELSE now() + interval '1 day' END WHERE media_id LIKE 'w%'`, on); err != nil {
			t.Fatal(err)
		}
	}
	file := clip(t, 6, 1, false)
	hold(true)
	watch(t, st, w, objs, "1", "fb:page:1", file)
	if runs, err := st.SpeechRuns(ctx); err != nil || len(runs) != 0 || asked != 0 {
		t.Fatalf("while videos wait: asked %d, %v %v", asked, runs, err)
	}
	// Old posts' videos wait by design: they hold nothing back.
	if _, err := st.DB.Exec(ctx, `UPDATE analysis.media_jobs SET history = true WHERE media_id LIKE 'w%'`); err != nil {
		t.Fatal(err)
	}
	hold(true)
	watch(t, st, w, objs, "2", "fb:page:1", clip(t, 6, 2, false))
	if asked != 1 {
		t.Fatalf("asked %d times while only old ones wait", asked)
	}
	hold(false)
	// Nobody else while a worker holds the model.
	if ok, err := st.ClaimSpeechCompare(ctx, newSpeech, 30, 72*time.Hour, time.Minute); err != nil || !ok {
		t.Fatal(ok, err)
	}
	watch(t, st, w, objs, "3", "fb:page:2", clip(t, 6, 3, false))
	if err := st.ReleaseSpeechCompare(ctx, newSpeech); err != nil || asked != 1 {
		t.Fatalf("asked %d times, %v", asked, err)
	}
	// No speech, no link to the post, no account: not compared.
	today.Speech = ""
	today.Hear = func([]byte, string, int) (string, bool, error) { return "", false, nil }
	watch(t, st, w, objs, "4", "fb:page:3", clip(t, 6, 4, false))
	today.Hear = func([]byte, string, int) (string, bool, error) { return "كلام", false, nil }
	watch(t, st, w, objs, "x5", "fb:page:3", clip(t, 6, 5, false))
	watch(t, st, w, objs, "6", "", clip(t, 6, 6, false))
	if asked != 1 {
		t.Fatalf("asked %d times", asked)
	}
	// 72 hours after the first one it is over.
	if _, err := st.DB.Exec(ctx, `UPDATE analysis.speech_comparison_runs SET started_at = now() - interval '73 hours'`); err != nil {
		t.Fatal(err)
	}
	watch(t, st, w, objs, "7", "fb:page:4", clip(t, 6, 7, false))
	runs, err := st.SpeechRuns(ctx)
	if err != nil || len(runs) != 1 || runs[0].StopAt.After(time.Now()) || runs[0].LastPlace != 1 || asked != 1 {
		t.Fatalf("asked %d times, %+v %v", asked, runs, err)
	}
}

// A failure is kept as that, without a number; a server that isn't there
// leaves nothing. The video's own result stands either way.
func TestSecondSpeechModelFails(t *testing.T) {
	for _, c := range []struct {
		name    string
		timeout time.Duration
		hear    func(ctx context.Context) error
		want    string
	}{
		{"error", time.Minute, func(context.Context) error { return errors.New("status 500") }, store.SpeechFailed},
		{"timeout", 50 * time.Millisecond, func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }, store.SpeechTimeout},
		{"unreachable", time.Minute, func(context.Context) error { return fmt.Errorf("dial: %w", provider.ErrUnavailable) }, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, w, _, second, objs := speechWorker(t, func(s *config.SpeechCompareConfig) { s.Timeout = c.timeout })
			second.Transcribing = c.hear
			watch(t, st, w, objs, "1", "fb:page:1", clip(t, 6, 1, false))
			cs := heardBoth(t, st)
			if c.want == "" && len(cs) != 0 || c.want != "" && (len(cs) != 1 || cs[0].Outcome != c.want || cs[0].Place != 0) {
				t.Fatalf("%+v", cs)
			}
			var done int
			if err := st.DB.QueryRow(context.Background(), `SELECT count(*) FROM analysis.media_analyses WHERE transcript <> ''`).Scan(&done); err != nil || done != 1 {
				t.Fatalf("%d results, %v", done, err)
			}
		})
	}
}

func TestSecondSpeechModelGetsPieces(t *testing.T) {
	st, w, _, second, objs := speechWorker(t, func(c *config.SpeechCompareConfig) { c.SplitSeconds = 34 })
	second.Hear = func(_ []byte, name string, most int) (string, bool, error) {
		if name != "audio.wav" || most == 0 {
			t.Errorf("not a piece: %s %d", name, most)
		}
		return "قطعة", false, nil
	}
	watch(t, st, w, objs, "1", "fb:page:1", clip(t, 65, 1, false))
	if cs := heardBoth(t, st); len(cs) != 1 || cs[0].Pieces == nil || cs[0].Pieces.Sent < 2 {
		t.Fatalf("%+v", cs)
	}
}
