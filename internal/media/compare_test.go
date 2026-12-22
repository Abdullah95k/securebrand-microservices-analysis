package media_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/media"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// second is the second model of a test.
type second func(ctx context.Context, req provider.Request) (*provider.Response, error)

func (second) Name() string { return "own" }
func (s second) Complete(ctx context.Context, req provider.Request) (*provider.Response, error) {
	return s(ctx, req)
}

func says(sentiment string) string {
	return fmt.Sprintf(`{"ocr":"Network down","desc":"x","sent":%q,"conf":80,"topics":["other"]}`, sentiment)
}

// compareWorker is a worker whose images a second model reads too.
func compareWorker(t *testing.T, s second, edit func(*config.CompareConfig)) (*store.Store, *media.Worker, objects) {
	t.Helper()
	st, w, fp, objs := setupWith(t, func(a *config.Analysis) {
		a.Media.QR.Enabled = true
		a.Media.Compare = config.CompareConfig{Enabled: true, Provider: "own", Model: "own-model", Share: 1, MaxImages: 1000, Timeout: time.Minute}
		if edit != nil {
			edit(&a.Media.Compare)
		}
	})
	fp.Media = func(provider.Request) string { return says("negative") }
	w.P.Providers.Add("own", s, false, 0)
	return st, w, objs
}

// announce adds images (distinct files) and has the worker analyse them.
func announce(t *testing.T, st *store.Store, w *media.Worker, objs objects, jobs ...*core.MediaJob) {
	t.Helper()
	ctx := context.Background()
	for i, j := range jobs {
		if _, ok := objs["b/"+j.MediaID]; !ok {
			objs["b/"+j.MediaID] = pngBytes(t, 200+i, 100)
		}
	}
	if _, err := st.InsertMediaJobs(ctx, jobs, "analysis"); err != nil {
		t.Fatal(err)
	}
	for range jobs {
		if _, err := w.Once(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

func comparisons(t *testing.T, st *store.Store) []store.MediaComparison {
	t.Helper()
	cs, err := st.MediaComparisons(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

func analysedImages(t *testing.T, st *store.Store, sentiment string) (n int) {
	t.Helper()
	if err := st.DB.QueryRow(context.Background(), `SELECT count(*) FROM analysis.media_analyses a JOIN analysis.media_jobs j USING (media_id)
		WHERE a.result->>'sentiment' = $1 AND j.state = 'done'`, sentiment).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSecondModelReadsTheSameImage(t *testing.T) {
	var st *store.Store
	var got provider.Request
	st, w, objs := compareWorker(t, func(_ context.Context, req provider.Request) (*provider.Response, error) {
		got = req
		// The image's own result is stored, and its file let go, before.
		if n := analysedImages(t, st, "negative"); n != 1 {
			t.Errorf("%d results stored before the second reading", n)
		}
		return &provider.Response{Text: says("neutral")}, nil
	}, nil)
	const id = "tt:media:own"
	objs["b/"+id] = qrPNG(t, "https://example.com/x", 400, 400, 300)
	announce(t, st, w, objs, contractJob(id, "content", "a1", 72*time.Hour))
	w.WaitCompared()
	if got.Model != "own-model" || got.Effort != "" || got.Thinking != "" || len(got.Images) != 1 || !strings.Contains(got.System, "JSON") && got.Schema == nil {
		t.Fatalf("asked %+v", got.Model)
	}
	cs := comparisons(t, st)
	if len(cs) != 1 {
		t.Fatalf("%d comparisons", len(cs))
	}
	c := cs[0]
	if c.MediaID != id || c.Kind != "content" || c.Outcome != store.CompareOK || c.Reference.Sentiment != "negative" || c.Result.Sentiment != "neutral" ||
		c.ReferenceModel == "" || c.PromptVersion == "" {
		t.Fatalf("kept %+v", c)
	}
	// Its QR code stays with the analysis, where an erasure looks for it.
	if len(storedQR(t, st, id)) != 1 || len(c.Reference.QRCodes) != 0 {
		t.Fatal("QR codes: want one in the analysis, none in the comparison")
	}
	if analysedImages(t, st, "negative") != 1 {
		t.Fatal("the second reading changed the result")
	}
}

func TestSecondModelFails(t *testing.T) {
	for _, c := range []struct {
		name, want string // want "": nothing kept
		answer     second
	}{
		{"invalid", store.CompareInvalid, func(context.Context, provider.Request) (*provider.Response, error) {
			return &provider.Response{Text: "I see a phone"}, nil
		}},
		{"cut short", store.CompareCutShort, func(context.Context, provider.Request) (*provider.Response, error) {
			return &provider.Response{Text: `{"ocr":"a`, Truncated: true}, nil
		}},
		{"refused", store.CompareRefused, func(context.Context, provider.Request) (*provider.Response, error) {
			return &provider.Response{Refused: true}, nil
		}},
		{"timeout", store.CompareTimeout, func(ctx context.Context, _ provider.Request) (*provider.Response, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}},
		{"down", "", func(context.Context, provider.Request) (*provider.Response, error) {
			return nil, &provider.Error{Retryable: true, Err: errors.New("connection refused")}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, w, objs := compareWorker(t, c.answer, func(cc *config.CompareConfig) {
				if c.want == store.CompareTimeout {
					cc.Timeout = 50 * time.Millisecond
				}
			})
			announce(t, st, w, objs, contractJob("tt:media:1", "content", "a1", 72*time.Hour))
			w.WaitCompared()
			cs := comparisons(t, st)
			if c.want == "" && len(cs) != 0 || c.want != "" && (len(cs) != 1 || cs[0].Outcome != c.want || cs[0].Result != nil) {
				t.Fatalf("kept %+v", cs)
			}
			if analysedImages(t, st, "negative") != 1 {
				t.Fatal("the image's own result isn't stored")
			}
		})
	}
}

func TestSecondModelSample(t *testing.T) {
	asked := 0
	answer := func(context.Context, provider.Request) (*provider.Response, error) {
		asked++
		return &provider.Response{Text: says("negative")}, nil
	}
	job := func(id, role string) *core.MediaJob { return contractJob(id, role, id, 72*time.Hour) }

	// Off, it is never asked.
	st, w, objs := compareWorker(t, answer, func(c *config.CompareConfig) { c.Enabled = false })
	announce(t, st, w, objs, job("tt:media:1", "content"))
	w.WaitCompared()
	if asked != 0 {
		t.Fatal("asked while off")
	}

	// Nor for an account's own picture; and the test ends at max_images.
	st, w, objs = compareWorker(t, answer, func(c *config.CompareConfig) { c.MaxImages = 2 })
	pp := job("tt:media:pp", "profile_picture")
	pp.OwnerContentID = pp.SourceID
	for _, j := range []*core.MediaJob{pp, job("tt:media:1", "content"), job("tt:media:2", "content"), job("tt:media:3", "content")} {
		objs["b/"+j.MediaID] = pngBytes(t, 200+len(objs), 100)
		announce(t, st, w, objs, j)
		w.WaitCompared()
	}
	cs := comparisons(t, st)
	if asked != 2 || len(cs) != 2 || cs[0].MediaID == pp.MediaID || cs[1].MediaID == pp.MediaID {
		t.Fatalf("asked %d times, %d kept", asked, len(cs))
	}
}

func TestSecondModelNeverHoldsTheWorkers(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	asked := 0
	st, w, objs := compareWorker(t, func(context.Context, provider.Request) (*provider.Response, error) {
		asked++
		close(started)
		<-release
		return &provider.Response{Text: says("negative")}, nil
	}, nil)
	announce(t, st, w, objs, contractJob("tt:media:1", "content", "a1", 72*time.Hour))
	<-started
	objs["b/tt:media:2"] = pngBytes(t, 300, 100)
	announce(t, st, w, objs, contractJob("tt:media:2", "content", "a2", 72*time.Hour))
	if n := analysedImages(t, st, "negative"); n != 2 {
		t.Fatalf("%d of 2 images analysed while the second model is busy", n)
	}
	close(release)
	w.WaitCompared()
	if cs := comparisons(t, st); asked != 1 || len(cs) != 1 || cs[0].MediaID != "tt:media:1" {
		t.Fatalf("asked %d times, %d kept", asked, len(cs))
	}
}
