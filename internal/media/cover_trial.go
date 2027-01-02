package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/pipeline"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

// CoverTrial reads some posts' covers and videos in both ways, twice each: as
// without media.video.with_cover, each in a request of its own, and together
// in one. The requests are production's own, but for what is said in the
// video: it is left out of all of them. It makes paid calls, stores nothing
// but what they cost, and takes no file from the queue.
type CoverTrial struct {
	W     *Worker
	Posts int
	Seed  uint64
	// MaxUSD ends the trial once it has cost this much.
	MaxUSD float64

	mu    sync.Mutex
	spent float64
}

// Ways of asking about a cover and a video.
const (
	coverAlone = iota
	videoAlone
	bothInOne
	coverWays
)

// CoverReading is what one post's readings gave, by way; nil: no usable
// answer.
type CoverReading [coverWays][2]*core.MediaResult

// CoverWay is what the requests of one way took.
type CoverWay struct {
	Name             string
	Requests, Failed int
	Usage            provider.Usage
	USD              float64
}

const (
	coverTrialSpares = 3 // times the posts wanted are drawn: files go meanwhile
	coverTrialAtOnce = 4
)

// Run reads the posts. gone is how many were passed over: one of their files
// is deleted by now or can't be read.
func (t *CoverTrial) Run(ctx context.Context) (posts []CoverReading, ways [coverWays]CoverWay, gone int, err error) {
	ways[coverAlone].Name, ways[videoAlone].Name, ways[bothInOne].Name = "cover alone", "video alone", "both in one"
	pairs, err := t.W.P.Store.SampleCovers(ctx, t.Posts*coverTrialSpares, t.Seed)
	if err != nil {
		return nil, ways, 0, err
	}
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var wg sync.WaitGroup
	next, taken := 0, 0 // taken: read, or being read
	for range coverTrialAtOnce {
		wg.Go(func() {
			for ctx.Err() == nil {
				t.mu.Lock()
				if taken >= t.Posts || next >= len(pairs) {
					t.mu.Unlock()
					return
				}
				p := pairs[next]
				next, taken = next+1, taken+1
				t.mu.Unlock()
				r, err := t.read(ctx, p, &ways)
				if err != nil {
					stop(err)
					return
				}
				t.mu.Lock()
				if r == nil {
					gone, taken = gone+1, taken-1
				} else {
					posts = append(posts, *r)
				}
				t.mu.Unlock()
			}
		})
	}
	wg.Wait()
	return posts, ways, gone, context.Cause(ctx)
}

// read asks about one post; nil when one of its files is gone.
func (t *CoverTrial) read(ctx context.Context, p store.CoverPair, ways *[coverWays]CoverWay) (*CoverReading, error) {
	w := t.W
	owner, err := w.P.Store.OwnerContext(ctx, p.Video.OwnerContentID)
	if err != nil {
		return nil, err
	}
	if w.waitForOwner(p.Video, owner) != nil || w.policySkip(p.Cover) != "" || w.policySkip(p.Video) != "" {
		return nil, nil
	}
	c, err := t.coverImage(ctx, p.Cover)
	if err != nil || c == nil {
		return nil, err
	}
	frames, err := t.videoFrames(ctx, p.Video)
	if err != nil || len(frames) == 0 {
		return nil, err
	}
	var r CoverReading
	for pass := range r[0] {
		for way, ask := range []struct {
			route, about string
			job          core.MediaJob
			images       []provider.Image
		}{
			coverAlone: {core.RouteImage, prompt.MediaAbout(p.Cover.Role), p.Cover, c},
			videoAlone: {core.RouteVideo, prompt.MediaAbout(p.Video.Role), p.Video, frames},
			bothInOne:  {core.RouteVideo, t.W.P.MediaParts().Cover(), p.Video, slices.Concat(frames, c)},
		} {
			if r[way][pass], err = t.ask(ctx, &ways[way], ask.route, ask.about, ask.job, owner, ask.images); err != nil {
				return nil, err
			}
		}
	}
	return &r, nil
}

// unreadable are the errors of a file that is passed over.
func unreadable(err error) bool {
	return slices.ContainsFunc([]error{ErrGone, ErrTooLarge, ErrUndecodable, ErrNotReadYet}, func(e error) bool { return errors.Is(err, e) })
}

func (t *CoverTrial) coverImage(ctx context.Context, j core.MediaJob) ([]provider.Image, error) {
	var buf bytes.Buffer
	_, err := t.W.Objects.Fetch(ctx, j.Bucket, j.Key, t.W.Cfg.ImageMaxBytes, &buf)
	var img []byte
	if err == nil {
		img, _, _, err = t.W.readImage(ctx, j, buf.Bytes())
	}
	if err != nil {
		if unreadable(err) {
			err = nil
		}
		return nil, err
	}
	return []provider.Image{{MediaType: "image/jpeg", Data: img}}, nil
}

func (t *CoverTrial) videoFrames(ctx context.Context, j core.MediaJob) ([]provider.Image, error) {
	path, err := t.W.fetchVideo(ctx, j)
	if err != nil {
		if unreadable(err) {
			err = nil
		}
		return nil, err
	}
	defer func() { _ = os.Remove(path) }()
	f, err := t.W.video(ctx, j, path, 0, false)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("analysis: a video of the comparison has no frames", "media", j.MediaID, "err", err)
			err = nil
		}
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return t.W.frames(j, f)
}

// ask sends one request. One that fails is counted; only a spent limit ends
// the trial.
func (t *CoverTrial) ask(ctx context.Context, way *CoverWay, route, about string, j core.MediaJob, owner store.Owner, images []provider.Image) (*core.MediaResult, error) {
	t.mu.Lock()
	spent := t.spent
	t.mu.Unlock()
	if spent >= t.MaxUSD {
		return nil, fmt.Errorf("stopped: the comparison has cost $%.2f, its limit is $%.2f", spent, t.MaxUSD)
	}
	w := t.W
	rc := w.P.Cfg.Routes[route]
	asks := w.asks()
	req := w.request(rc, j, owner, asks, about, "", images)
	resp, err := w.P.Providers.Complete(ctx, rc.Provider, req)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var cost float64
	if err == nil {
		cost = w.P.Pricing.Cost(rc.Model, resp.Usage, false)
		w.record(ctx, req.ID, pipeline.RouteCompare, rc.Provider, rc.Model, false, j.MediaID, resp, cost)
	} else {
		slog.Warn("analysis: a request of the comparison failed", "way", way.Name, "err", err)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	way.Requests++
	if err != nil {
		way.Failed++
		return nil, nil
	}
	t.spent += cost
	way.USD += cost
	way.Usage.InputTokens += resp.Usage.InputTokens
	way.Usage.OutputTokens += resp.Usage.OutputTokens
	way.Usage.CacheReadTokens += resp.Usage.CacheReadTokens
	way.Usage.CacheWriteTokens += resp.Usage.CacheWriteTokens
	if !resp.Refused {
		if r, _, err := w.reading(j, asks.parts.PromptVersion(), resp.Text); err == nil {
			return &r, nil
		}
	}
	way.Failed++
	return nil, nil
}

// Share is a part of a whole, as counted over posts, and how far chance
// moves the difference from another one.
type Share struct {
	// Of is how many things are looked for. Again is the share of them that
	// another reading of today's way gives too, Kept the share that a reading
	// of both in one request gives.
	Of          int
	Again, Kept float64
	// Margin is two standard errors of Kept-Again, counted by posts.
	Margin float64
}

// Lost reports whether one request gives fewer of them than another reading of
// today's way does, beyond what chance explains.
func (s Share) Lost() bool { return s.Again-s.Kept > s.Margin }

// CoverKind is what becomes of one kind of thing that the readings give.
type CoverKind struct {
	Name string
	// Decides: with_cover is judged by it.
	Decides bool
	// Today and Together are how many a post has, in the cover's and the
	// video's own readings together and in one request about both.
	Today, Together float64
	All             Share
	// Only are those the cover's own reading gives and its video's doesn't,
	// in CoverPosts of 100 posts.
	Only       Share
	CoverPosts float64
	// Sure are those that both readings of the cover give and none of the
	// video: Again is 1 by this choice.
	Sure Share
}

// coverKinds are the things compared.
var coverKinds = []struct {
	name    string
	decides bool
	of      func(*core.MediaResult) []string
}{
	{"names on our list", true, func(r *core.MediaResult) (out []string) {
		for _, e := range r.Entities {
			if e.ID != "" {
				out = append(out, e.ID)
			}
		}
		return out
	}},
	{"names, all", false, func(r *core.MediaResult) (out []string) {
		for _, e := range r.Entities {
			if e.ID != "" {
				out = append(out, e.ID)
			} else {
				out = append(out, strings.ToLower(e.Name))
			}
		}
		return out
	}},
	{"topics", true, func(r *core.MediaResult) []string { return r.Topics }},
	{"areas of topics", false, func(r *core.MediaResult) (out []string) {
		for _, t := range r.Topics {
			area, _, _ := strings.Cut(t, ".")
			out = append(out, area)
		}
		return out
	}},
}

// CoverCounts counts what one request about both keeps of what two gave. Posts
// without an answer in one of their readings are left out: read is how many
// there are.
func CoverCounts(posts []CoverReading) (out []CoverKind, read int) {
	posts = slices.DeleteFunc(slices.Clone(posts), func(r CoverReading) bool {
		return slices.ContainsFunc(r[:], func(w [2]*core.MediaResult) bool { return w[0] == nil || w[1] == nil })
	})
	n := float64(max(len(posts), 1))
	for _, kind := range coverKinds {
		k := CoverKind{Name: kind.name, Decides: kind.decides}
		var all, only, sure tally
		for _, r := range posts {
			var of [coverWays][2]map[string]bool
			for w := range r {
				for pass, mr := range r[w] {
					of[w][pass] = set(kind.of(mr))
				}
			}
			one := of[bothInOne]
			today := [2]map[string]bool{union(of[coverAlone][0], of[videoAlone][0]), union(of[coverAlone][1], of[videoAlone][1])}
			k.Today += float64(len(today[0])+len(today[1])) / 2 / n
			k.Together += float64(len(one[0])+len(one[1])) / 2 / n
			var a, o [3]float64 // things, found again today, found in one
			count := func(c *[3]float64, things map[string]bool, again map[string]bool) {
				for x := range things {
					c[0]++
					c[1] += is(again[x])
					c[2] += (is(one[0][x]) + is(one[1][x])) / 2
				}
			}
			for pass := range today {
				other := today[1-pass]
				count(&a, today[pass], other)
				news := minus(of[coverAlone][pass], of[videoAlone][pass])
				k.CoverPosts += 100 * is(len(news) > 0) / 2 / n
				count(&o, news, other)
			}
			all, only = append(all, a), append(only, o)
			var s [3]float64
			for x := range minus(of[coverAlone][0], union(of[videoAlone][0], of[videoAlone][1])) {
				if of[coverAlone][1][x] {
					count(&s, map[string]bool{x: true}, today[1])
				}
			}
			sure = append(sure, s)
		}
		k.All, k.Only, k.Sure = all.share(), only.share(), sure.share()
		out = append(out, k)
	}
	return out, len(posts)
}

// CoverText is how many characters of text a post's readings hold: what the
// cover's and the video's own hold together, and one request's about both.
func CoverText(posts []CoverReading) (today, together float64) {
	var n float64
	length := func(r *core.MediaResult) float64 { return float64(utf8.RuneCountInString(r.TextInImage)) }
	for _, r := range posts {
		for pass := range r[0] {
			if c, v, b := r[coverAlone][pass], r[videoAlone][pass], r[bothInOne][pass]; c != nil && v != nil && b != nil {
				n, today, together = n+1, today+length(c)+length(v), together+length(b)
			}
		}
	}
	return today / max(n, 1), together / max(n, 1)
}

// CoverMoods is how often a video's mood differs, in shares of the posts:
// between two readings of the video alone, and between those and one with its
// cover; margin is two standard errors of the difference.
func CoverMoods(posts []CoverReading) (again, with, margin float64) {
	var t tally
	for _, r := range posts {
		v, b := r[videoAlone], r[bothInOne]
		if v[0] == nil || v[1] == nil || b[0] == nil || b[1] == nil {
			continue
		}
		differ := func(a, b *core.MediaResult) float64 { return is(a.Sentiment != b.Sentiment) }
		t = append(t, [3]float64{1, differ(v[0], v[1]), (differ(v[0], b[0]) + differ(v[0], b[1]) + differ(v[1], b[0]) + differ(v[1], b[1])) / 4})
	}
	s := t.share()
	return s.Again, s.Kept, s.Margin
}

// tally holds, by post, how many things were looked for, and how many of them
// were found again in today's way and in one request.
type tally [][3]float64

func (t tally) share() (s Share) {
	var sum [3]float64
	for _, p := range t {
		for i, x := range p {
			sum[i] += x
		}
	}
	if sum[0] == 0 {
		return Share{}
	}
	s = Share{Of: int(sum[0]), Again: sum[1] / sum[0], Kept: sum[2] / sum[0]}
	var off float64
	for _, p := range t {
		d := p[2] - p[1] - (s.Kept-s.Again)*p[0]
		off += d * d
	}
	s.Margin = 2 * math.Sqrt(off) / sum[0]
	return s
}

func is(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func set(xs []string) map[string]bool {
	m := map[string]bool{}
	for _, x := range xs {
		m[x] = true
	}
	return m
}

func union(a, b map[string]bool) map[string]bool {
	m := map[string]bool{}
	for x := range a {
		m[x] = true
	}
	for x := range b {
		m[x] = true
	}
	return m
}

func minus(a, b map[string]bool) map[string]bool {
	m := map[string]bool{}
	for x := range a {
		if !b[x] {
			m[x] = true
		}
	}
	return m
}
