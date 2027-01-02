package media

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"math"
	"math/rand/v2"
	"slices"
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
	All   int // or so many in all, the platforms taking turns
	Since time.Time
	Seed  uint64
	// Side: each picture is also given along, its longer side at most this
	// long (0: it isn't), so small writing stays readable.
	Side int
	// Widths: a picture with writing in it is also asked about at most so
	// many pixels wide, where that makes it smaller than it is sent.
	Widths []int
}

// trialWritten: a picture has writing in it when so many letters of it were
// read before. A shop's name on a wall is less, a news card more.
const trialWritten = 20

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
	written, err := w.written(ctx, c, ps)
	if err != nil {
		return nil, 0, err
	}
	for _, p := range ps {
		q, err := w.trialQuestion(ctx, p.Job, c, written[p.Job.MediaID])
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

func (w *Worker) drawPictures(ctx context.Context, run string, c TrialSample) ([]pipeline.TrialQuestion, int, error) {
	qs, ps, gone, err := w.samplePictures(ctx, c)
	if err != nil {
		return nil, gone, err
	}
	return qs, gone, w.P.Store.SaveTrialPictures(ctx, run, ps)
}

// written are those of some pictures that have writing in them, if that
// matters to the sample.
func (w *Worker) written(ctx context.Context, c TrialSample, ps []store.TrialPicture) (map[string]bool, error) {
	if len(c.Widths) == 0 {
		return nil, nil
	}
	ids := make([]string, len(ps))
	for i, p := range ps {
		ids[i] = p.Job.MediaID
	}
	return w.P.Store.PicturesWritten(ctx, ids, trialWritten)
}

// LoadPictures draws up to n pictures for a load test (pipeline.ServerLoad) as
// a trial does, and keeps nothing.
func (w *Worker) LoadPictures(ctx context.Context, n int, since time.Time, seed uint64) ([]pipeline.TrialQuestion, error) {
	qs, _, _, err := w.samplePictures(ctx, TrialSample{All: n, Since: since, Seed: seed})
	return qs, err
}

// takeTurns puts the pictures of several platforms in turns, each platform's in
// its order.
func takeTurns(jobs []core.MediaJob) []core.MediaJob {
	type placed struct {
		job core.MediaJob
		nth int
	}
	ps, have := make([]placed, len(jobs)), map[string]int{}
	for i, j := range jobs {
		ps[i] = placed{j, have[j.Platform]}
		have[j.Platform]++
	}
	slices.SortStableFunc(ps, func(a, b placed) int { return a.nth - b.nth })
	out := make([]core.MediaJob, len(ps))
	for i, p := range ps {
		out[i] = p.job
	}
	return out
}

func (w *Worker) samplePictures(ctx context.Context, c TrialSample) (qs []pipeline.TrialQuestion, ps []store.TrialPicture, gone int, err error) {
	jobs, err := w.P.Store.SampleTrialPictures(ctx, c.Since, max(c.Each, c.All)*trialSpares, c.Seed)
	if err != nil {
		return nil, nil, 0, err
	}
	enough := func(platform string, have map[string]int) bool { return have[platform] >= c.Each }
	if c.All > 0 {
		jobs, enough = takeTurns(jobs), func(string, map[string]int) bool { return len(qs) >= c.All }
	}
	drawn := make([]store.TrialPicture, len(jobs))
	for i, j := range jobs {
		drawn[i].Job = j
	}
	written, err := w.written(ctx, c, drawn)
	if err != nil {
		return nil, nil, 0, err
	}
	have, seen := map[string]int{}, map[string]bool{}
	for _, j := range jobs {
		if enough(j.Platform, have) || j.Sha256 != "" && seen[j.Sha256] || w.policySkip(j) != "" {
			continue
		}
		q, err := w.trialQuestion(ctx, j, c, written[j.MediaID])
		if err != nil {
			return nil, nil, 0, err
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
		return nil, nil, gone, errors.New("no picture to read: none was announced since then, or their files are gone")
	}
	// In any order, so that a model which reads only some gets every platform.
	rnd := rand.New(rand.NewPCG(c.Seed, 1)) // #nosec G404 -- a sample's order
	rnd.Shuffle(len(qs), func(i, j int) { qs[i], qs[j], ps[i], ps[j] = qs[j], qs[i], ps[j], ps[i] })
	for i := range qs {
		qs[i].Request, ps[i].Request = i+1, i+1
	}
	return qs, ps, gone, nil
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
func (w *Worker) trialQuestion(ctx context.Context, j core.MediaJob, c TrialSample, written bool) (*pipeline.TrialQuestion, error) {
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
	if err == nil && c.Side > 0 {
		larger, err = shrink(full, c.Side)
	}
	narrow := map[int][]byte{}
	for _, width := range c.Widths {
		if side := sideAt(full, w.Cfg.ImageMaxSide, width); err == nil && written && side > 0 {
			narrow[width], err = shrink(full, side)
		}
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
	build := func(img []byte) func(context.Context, string) (provider.Request, error) {
		return func(_ context.Context, model string) (provider.Request, error) {
			rc := w.P.Cfg.Routes[core.RouteImage]
			rc.Model = model
			return w.request(rc, j, owner, system, schema, prompt.MediaAbout(j.Role), "", []provider.Image{{MediaType: "image/jpeg", Data: img}}), nil
		}
	}
	q := &pipeline.TrialQuestion{Route: core.RouteImage, Size: 1, Out: trialOut, Loose: schema, Picture: picture, Build: build(img),
		Check: func(answer string) (map[string]any, int) {
			r, problems, err := w.reading(j, answer)
			if err != nil {
				return nil, 0
			}
			return map[string]any{j.MediaID: r}, problems.InvalidTopics
		}}
	if len(narrow) > 0 {
		q.Narrow = map[int]func(context.Context, string) (provider.Request, error){}
		for width, small := range narrow {
			q.Narrow[width] = build(small)
		}
	}
	return q, nil
}

// sideAt is the longer side of a picture at most width wide and maxSide long;
// 0 when that is no smaller than the picture at most maxSide long.
func sideAt(img image.Image, maxSide, width int) int {
	if img == nil || width <= 0 {
		return 0
	}
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	sent := max(w, h)
	if maxSide > 0 {
		sent = min(sent, maxSide)
	}
	side := width
	if h > w {
		side = width * h / w
	}
	if side >= sent {
		return 0
	}
	return side
}
