package media

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"math"
	"math/rand/v2"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

const (
	// trialOut is the answer expected for a picture, in tokens, on the high
	// side.
	trialOut = 500
	// trialSpares is how many times the pictures wanted are drawn, since
	// some files are deleted by now or can't be read.
	trialSpares = 5
	// trialCopySide: a copy for a person's page has at most as many pixels as
	// a square with this side. A long screenshot keeps its small writing so.
	trialCopySide = 800
)

// TrialSample says which pictures a new run of a trial of models reads.
type TrialSample struct {
	Each  int // of each platform
	Since time.Time
	Seed  uint64
	// Side: each picture is also given along, its longer side at most this
	// long (0: it isn't), so small writing stays readable.
	Side int
}

// TrialPictures draws a run's pictures, or finds those it has, and asks
// about each as production does (pipeline.ModelTrial). Pictures whose file
// is gone by now are left out and counted. The files are held in memory, as
// small as they are sent.
func (w *Worker) TrialPictures(ctx context.Context, run string, c TrialSample) (qs []pipeline.TrialQuestion, gone int, err error) {
	ps, err := w.P.Store.TrialPictures(ctx, run)
	if err != nil {
		return nil, 0, err
	}
	if len(ps) == 0 {
		return w.drawPictures(ctx, run, c)
	}
	for _, p := range ps {
		q, err := w.trialQuestion(ctx, p.Job, c.Side)
		if err != nil {
			return nil, 0, err
		}
		if q == nil {
			gone++
			continue
		}
		q.Request = p.Request
		qs = append(qs, *q)
	}
	return qs, gone, nil
}

func (w *Worker) drawPictures(ctx context.Context, run string, c TrialSample) (qs []pipeline.TrialQuestion, gone int, err error) {
	jobs, err := w.P.Store.SampleTrialPictures(ctx, c.Since, c.Each*trialSpares, c.Seed)
	if err != nil {
		return nil, 0, err
	}
	var ps []store.TrialPicture
	have, seen := map[string]int{}, map[string]bool{}
	for _, j := range jobs {
		if have[j.Platform] >= c.Each || j.Sha256 != "" && seen[j.Sha256] || w.policySkip(j) != "" {
			continue
		}
		q, err := w.trialQuestion(ctx, j, c.Side)
		if err != nil {
			return nil, 0, err
		}
		if q == nil {
			gone++
			continue
		}
		have[j.Platform]++
		seen[j.Sha256] = true
		qs, ps = append(qs, *q), append(ps, store.TrialPicture{Job: j})
	}
	if len(qs) == 0 {
		return nil, gone, errors.New("no picture to read: none was announced since then, or their files are gone")
	}
	// In any order, so that a model which reads only some gets every platform.
	rnd := rand.New(rand.NewPCG(c.Seed, 1)) // #nosec G404 -- a sample's order
	rnd.Shuffle(len(qs), func(i, j int) { qs[i], qs[j], ps[i], ps[j] = qs[j], qs[i], ps[j], ps[i] })
	for i := range qs {
		qs[i].Request, ps[i].Request = i+1, i+1
	}
	return qs, gone, w.P.Store.SaveTrialPictures(ctx, run, ps)
}

// TrialCopy is a small copy of a trial's picture, for a person's page.
func TrialCopy(picture []byte) ([]byte, error) {
	img, err := jpeg.Decode(bytes.NewReader(picture))
	if err != nil {
		return nil, err
	}
	w, h := float64(img.Bounds().Dx()), float64(img.Bounds().Dy())
	return shrink(img, int(trialCopySide*math.Sqrt(max(w, h)/min(w, h))))
}

// trialQuestion asks about one picture; nil when there is nothing to ask:
// its file is gone or can't be read, or its post isn't stored yet.
func (w *Worker) trialQuestion(ctx context.Context, j core.MediaJob, side int) (*pipeline.TrialQuestion, error) {
	owner, err := w.P.Store.OwnerContext(ctx, j.OwnerContentID)
	if err != nil {
		return nil, err
	}
	if w.waitForOwner(j, owner) != nil {
		return nil, nil
	}
	var img, larger []byte
	var full image.Image
	var buf bytes.Buffer
	if _, err = w.Objects.Fetch(ctx, j.Bucket, j.Key, w.Cfg.ImageMaxBytes, &buf); err == nil {
		img, _, full, err = w.readImage(ctx, j, buf.Bytes())
	}
	if err == nil && side > 0 {
		larger, err = shrink(full, side)
	}
	if err != nil {
		if unreadable(err) {
			err = nil
		}
		return nil, err
	}
	system, schema := w.prompts()
	var picture *pipeline.TrialPicture
	if larger != nil {
		picture = &pipeline.TrialPicture{MediaID: j.MediaID, JPEG: larger}
	}
	return &pipeline.TrialQuestion{Route: core.RouteImage, Size: 1, Out: trialOut, Loose: schema, Picture: picture,
		Build: func(_ context.Context, model string) (provider.Request, error) {
			rc := w.P.Cfg.Routes[core.RouteImage]
			rc.Model = model
			return w.request(rc, j, owner, system, schema, prompt.MediaAbout(j.Role), "", []provider.Image{{MediaType: "image/jpeg", Data: img}}), nil
		},
		Check: func(answer string) (map[string]any, int) {
			r, problems, err := w.reading(j, answer)
			if err != nil {
				return nil, 0
			}
			return map[string]any{j.MediaID: r}, problems.InvalidTopics
		}}, nil
}
