package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/taxonomy"
)

const (
	// trialOut is the answer expected for a picture, in tokens, on the high
	// side.
	trialOut = 500
	// trialSeeOut is the same for a request that only perceives: more writing,
	// a longer description, and nothing judged.
	trialSeeOut = 700
	// trialWholeOut is what the answer about the whole post adds (TrialSeen).
	trialWholeOut = 80
	// trialSpares is how many times the pictures wanted are drawn, since
	// some files are deleted by now or can't be read.
	trialSpares = 5
	// trialCopySide: a copy for a person's page has at most as many pixels as
	// a square with this side. A long screenshot keeps its small writing so.
	trialCopySide = 800
)

// TrialSample says which pictures a new run of a trial of models reads.
type TrialSample struct {
	Each int // of each platform
	All  int // or so many in all, the platforms taking turns
	// Platforms are the only ones it draws from (none: all).
	Platforms []string
	Since     time.Time
	Seed      uint64
	// Side: each picture is also given along, its longer side at most this
	// long (0: it isn't), so small writing stays readable.
	Side int
	// Widths: a picture can also be asked about at most so many pixels wide,
	// where that makes it smaller than it is sent.
	Widths []int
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
		q, err := w.trialQuestion(ctx, p.Job, w.asks(), c)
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
	jobs, err := w.P.Store.SampleTrialPictures(ctx, c.Since, c.Platforms, max(c.Each, c.All)*trialSpares, c.Seed)
	if err != nil {
		return nil, nil, 0, err
	}
	enough := func(platform string, have map[string]int) bool { return have[platform] >= c.Each }
	if c.All > 0 {
		jobs, enough = takeTurns(jobs), func(string, map[string]int) bool { return len(qs) >= c.All }
	}
	have, seen := map[string]int{}, map[string]bool{}
	for _, j := range jobs {
		if enough(j.Platform, have) || j.Sha256 != "" && seen[j.Sha256] || w.policySkip(j) != "" {
			continue
		}
		q, err := w.trialQuestion(ctx, j, w.asks(), c)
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

// TrialSeen puts together what a run asks about its posts' pictures: each as
// production does (t.Picture), and with it about the post as a whole (t.Seen).
// A new run's posts are drawn here, c.All of them, the platforms taking turns:
// posts with a text and one file, a picture that still waits to be read, since
// its file is deleted soon after. The files are held in memory. without is how
// many were passed over, their file gone or unreadable.
func (w *Worker) TrialSeen(ctx context.Context, t *pipeline.ModelTrial, c TrialSample) (without int, err error) {
	st := w.P.Store
	texts, err := st.TrialTexts(ctx, t.Run)
	if err != nil {
		return 0, err
	}
	if slices.ContainsFunc(texts, func(x store.TrialText) bool { return x.Route != core.RoutePost }) {
		return 0, fmt.Errorf("run %q has comments: today+seen draws posts whose picture still waits, in a --run of their own", t.Run)
	}
	var jobs []core.MediaJob
	if len(texts) == 0 {
		jobs, err = st.SampleOnlyPictures(ctx, c.Since, c.All*trialSpares, c.Seed)
		jobs = takeTurns(jobs)
	} else {
		ids := make([]string, len(texts))
		for i, x := range texts {
			ids[i] = x.ContentID
		}
		c.All = len(ids)
		jobs, err = st.PicturesOfPosts(ctx, ids)
	}
	if err != nil {
		return 0, err
	}
	owners := make([]string, len(jobs))
	for i, j := range jobs {
		owners[i] = j.OwnerContentID
	}
	posts, err := st.ItemsByID(ctx, owners)
	if err != nil {
		return 0, err
	}
	judged, tax := w.asksAs(false), w.P.Taxonomy()
	parts := judged.parts
	parts.Whole = true
	system, schema := prompt.MediaSystem(tax, parts), prompt.MediaSchema(tax, parts)
	var drawn []core.Item
	asks := map[string][2]pipeline.TrialQuestion{}
	for _, j := range jobs {
		post, ok := posts[j.OwnerContentID]
		if !ok || post.Kind != core.KindPost || post.Status != core.StatusVisible || strings.TrimSpace(post.Text) == "" || len(post.MediaIDs) > 1 || w.policySkip(j) != "" {
			continue
		}
		if len(drawn) == c.All {
			break
		}
		q, err := w.trialQuestion(ctx, j, judged, TrialSample{})
		if err != nil {
			return 0, err
		}
		if q == nil {
			without++
			continue
		}
		drawn = append(drawn, post)
		asks[post.ContentID] = seenQuestions(j, &post, *q, system, schema, tax)
	}
	if len(texts) == 0 {
		if len(drawn) == 0 {
			return 0, errors.New("no post to read: none was announced since then whose only file is a picture that still waits")
		}
		if err := t.Take(ctx, drawn, c.Seed); err != nil {
			return 0, err
		}
		if texts, err = st.TrialTexts(ctx, t.Run); err != nil {
			return 0, err
		}
	}
	for _, x := range texts {
		if qs, ok := asks[x.ContentID]; ok {
			qs[0].Request, qs[1].Request = x.Place, x.Place
			t.Picture, t.Seen = append(t.Picture, qs[0]), append(t.Seen, qs[1])
		}
	}
	return without, nil
}

// seenQuestions are the two requests about a post's picture that q asks about:
// as production makes it, and the same with what the whole post is about, which
// system and schema ask for.
func seenQuestions(j core.MediaJob, post *core.Item, q pipeline.TrialQuestion, system string, schema map[string]any, tax *taxonomy.Taxonomy) [2]pipeline.TrialQuestion {
	build, check := q.Build, q.Check
	read := func(answer string) (store.SeenPicture, int, bool) {
		seen, dropped := check(answer)
		r, ok := seen[j.MediaID].(core.MediaResult)
		return store.SeenPicture{MediaID: j.MediaID, Kind: j.Kind, Result: r}, dropped, ok
	}
	picture, whole := q, q
	picture.Check = func(answer string) (map[string]any, int) {
		seen, dropped, ok := read(answer)
		if !ok {
			return nil, 0
		}
		return map[string]any{post.ContentID: map[string]any{"seen": seen}}, dropped
	}
	whole.Out, whole.Loose = trialOut+trialWholeOut, schema
	whole.Build = func(ctx context.Context, model string) (provider.Request, error) {
		req, err := build(ctx, model)
		req.System, req.Schema = system, schema
		if post.SourceName != "" { // the text's request says it, too
			req.User = "page: " + post.SourceName + "\n" + req.User
		}
		return req, err
	}
	whole.Check = func(answer string) (map[string]any, int) {
		seen, dropped, ok := read(answer)
		if !ok {
			return nil, 0
		}
		r, problems, err := prompt.ParseWhole(answer, tax)
		if err != nil {
			return nil, 0
		}
		return map[string]any{post.ContentID: store.SeenPost{Result: r, Seen: seen}}, dropped + problems.InvalidTopics
	}
	return [2]pipeline.TrialQuestion{picture, whole}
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

// trialQuestion asks about one picture, this way; nil when there is nothing to ask:
// its file is gone or can't be read, or its post isn't stored yet.
func (w *Worker) trialQuestion(ctx context.Context, j core.MediaJob, asks asking, c TrialSample) (*pipeline.TrialQuestion, error) {
	owner, err := w.P.Store.OwnerContext(ctx, j.OwnerContentID)
	if err != nil {
		return nil, err
	}
	if w.waitForOwner(j, owner) != nil {
		return nil, nil
	}
	if err := w.ownPage(ctx, j, &owner); err != nil {
		return nil, err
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
		if side := sideAt(full, w.Cfg.ImageMaxSide, width); err == nil && side > 0 {
			narrow[width], err = shrink(full, side)
		}
	}
	if err != nil {
		if unreadable(err) {
			err = nil
		}
		return nil, err
	}
	see := w.asksAs(true)
	var picture *pipeline.TrialPicture
	if larger != nil {
		picture = &pipeline.TrialPicture{MediaID: j.MediaID, JPEG: larger}
	}
	build := func(asks asking, img []byte) func(context.Context, string) (provider.Request, error) {
		return func(_ context.Context, model string) (provider.Request, error) {
			rc := w.P.Cfg.Routes[core.RouteImage]
			rc.Model = model
			return w.request(rc, j, owner, asks, prompt.MediaAbout(j.Role), "", []provider.Image{{MediaType: "image/jpeg", Data: img}}), nil
		}
	}
	check := func(asks asking) func(string) (map[string]any, int) {
		return func(answer string) (map[string]any, int) {
			r, problems, err := w.reading(j, asks.parts.PromptVersion(), answer)
			if err != nil {
				return nil, 0
			}
			return map[string]any{j.MediaID: r}, problems.InvalidTopics
		}
	}
	q := &pipeline.TrialQuestion{Route: core.RouteImage, Size: 1, Out: trialOut, Loose: asks.schema, Picture: picture, Build: build(asks, img),
		Check: check(asks), See: build(see, img), CheckSee: check(see), SeeOut: trialSeeOut}
	if len(narrow) > 0 {
		q.Narrow = map[int]func(context.Context, string) (provider.Request, error){}
		for width, small := range narrow {
			q.Narrow[width] = build(asks, small)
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
