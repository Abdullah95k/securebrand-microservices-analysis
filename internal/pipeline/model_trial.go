package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/textnorm"
)

// TrialToday is how a trial of models names the model that reads today, the
// one the others are compared with.
const TrialToday = "today"

const (
	// trialProbes is how many of a model's first requests decide whether it
	// can answer in the schema at all.
	trialProbes = 3
	// trialWait is the longest wait for one answer, further tries included.
	trialWait = 10 * time.Minute
	// trialGiveUp is after how many failed requests a model is left out for
	// now, and trialTime after how long: one that hangs holds nobody up.
	trialGiveUp = 5
	trialTime   = 75 * time.Minute
	// trialOut is the answer expected for a text, in tokens, on the high side.
	trialOut = 200
	// singleOut and singleOutText limit an answer that is asked for one by
	// one (ModelWay.Single), in tokens: so many, and so many a text. A
	// model that repeats itself doesn't end before its limit.
	singleOut, singleOutText = 2000, 600
)

// errTrialGiveUp ends one model's requests, not the others'.
var errTrialGiveUp = errors.New("left out for now")

// ModelWay is one model on trial, and how it is asked.
type ModelWay struct {
	// Model is its name at the provider; TrialToday is today's, as its
	// route asks it.
	Model string
	// Effort goes along as reasoning_effort ("" leaves it out). NoThink is
	// the other way to say that it shouldn't think, in the chat template.
	Effort  string
	NoThink bool
	// Single asks for each signal and for the kind of advertising on its
	// own, not for a list of what applies (prompt.SingleSchema).
	Single bool
	// Media tells it what the post's pictures and videos show, too
	// (prompt.Form.CommentMedia and PostMedia).
	Media bool
	// Again names a later version of that request ("+media2"), so that a run
	// that has one already asks anew. Whichever is named, the request is
	// today's, but with trialNamed posts are asked about each name in their
	// text, too (prompt.Form.Named).
	Again string
	// About asks about posts a second time, with what their pictures and videos
	// show, and only what each is about as a whole (prompt.Form.Whole); Seen
	// asks the same along with the post's picture (ModelTrial.Seen). Both leave
	// the names to the reading of the text (WholePost).
	About, Seen bool
	// Picture reads the posts' pictures as production does: what Seen is
	// measured by, and what About is told of them (ModelTrial.Picture).
	Picture bool
	// See asks only what is written and shown in a picture, as production does
	// with media.perceive_only (TrialQuestion.See).
	See bool
	// Width: it reads the pictures at most so many pixels wide, and only
	// those that are wider otherwise and in which today's model found writing
	// (trialWritten) the first time (0: every picture as it is).
	Width int
	// Free asks without an enforced schema: the schema stands in the
	// instructions.
	Free bool
	// Texts is how many texts it reads, in whole requests (0: all).
	Texts int
}

// TrialMedia ends the name of a way that is told what the post's pictures and
// videos show.
const TrialMedia = "+media"

// TrialSee is today's model asked about pictures as with media.perceive_only
// (ModelWay.See): its readings have no mood and no topics.
const TrialSee = TrialToday + "+see"

// trialAbout and TrialSeen end the names of the ways asked about posts as a
// whole (ModelWay.About, ModelWay.Seen), today's model alone.
const (
	trialAbout = "+about"
	TrialSeen  = "+seen"
)

// TrialPictures is the way that reads the pictures of a run's posts as
// production does (ModelWay.Picture). Its readings aren't the posts'.
const TrialPictures = TrialToday + "+picture"

// WholeWay says whether the name of a way is that of one asked about posts as a
// whole: its readings are parts that go over today's first (WholePost).
func WholeWay(name string) bool {
	return name == TrialToday+trialAbout || name == TrialToday+TrialSeen
}

// MediaWay says whether the name of a way is that of one told what the posts
// show, and what the same way without it is called.
func MediaWay(name string) (base string, ok bool) {
	if WholeWay(name) {
		return TrialToday, true
	}
	base, _, ok = cutMedia(name)
	return base, ok
}

// trialNamed is the version of TrialMedia that asks about each name.
const trialNamed = "3"

// NamedWay says whether the name of a way is that of one asked about each name
// of our list in a post's text.
func NamedWay(name string) bool {
	_, again, ok := cutMedia(name)
	return ok && again == trialNamed
}

func cutMedia(name string) (base, again string, ok bool) {
	i := strings.LastIndex(name, TrialMedia)
	if i < 0 {
		return name, "", false
	}
	again = name[i+len(TrialMedia):]
	if again != "" && (len(again) > 1 || again < "2" || again > "9") {
		return name, "", false
	}
	return name[:i], again, true
}

// trialWritten: a picture has writing in it when today's model read so many
// letters in it. A shop's name on a wall is less, a news card more.
const trialWritten = 20

// trialWidths is how narrow and how wide a picture on trial can be.
const trialMinWidth, trialMaxWidth = 200, 2000

// ParseModelWay reads MODEL[@EFFORT][+single][+media[2-9]][+WIDTH][:TEXTS],
// such as "moonshotai/Kimi-K2.6@none:300". The effort "nothink" stands for
// NoThink. Today's model is always there; on its own account it can be named
// only as "today+media", "today+640", "today+about", "today+seen" or
// "today+see".
func ParseModelWay(s string) (ModelWay, error) {
	w := ModelWay{}
	name, n, some := strings.Cut(strings.TrimSpace(s), ":")
	if some {
		var err error
		if w.Texts, err = strconv.Atoi(n); err != nil || w.Texts < 1 {
			return w, fmt.Errorf("model %q: after the colon comes how many texts it reads", s)
		}
	}
	if WholeWay(name) {
		w.Model, w.About, w.Seen = TrialToday, name == TrialToday+trialAbout, name == TrialToday+TrialSeen
		return w, nil
	}
	if name == TrialSee {
		w.Model, w.See = TrialToday, true
		return w, nil
	}
	if i := strings.LastIndex(name, "+"); i > 0 {
		if n, err := strconv.Atoi(name[i+1:]); err == nil {
			if n < trialMinWidth || n > trialMaxWidth {
				return w, fmt.Errorf("model %q: a picture is %d to %d pixels wide", s, trialMinWidth, trialMaxWidth)
			}
			name, w.Width = name[:i], n
		}
	}
	name, w.Again, w.Media = cutMedia(name)
	name, w.Single = strings.CutSuffix(name, "+single")
	w.Model, w.Effort, _ = strings.Cut(name, "@")
	if w.Again == trialNamed && w.Model != TrialToday {
		return w, fmt.Errorf("model %q: only today's model is asked about each name (+media%s)", s, trialNamed)
	}
	if w.Effort == "nothink" {
		w.Effort, w.NoThink = "", true
	}
	if w.Model == "" || slices.ContainsFunc([]string{TrialMedia, trialAbout, TrialSeen, strings.TrimPrefix(TrialSee, TrialToday)}, func(s string) bool { return strings.Contains(w.Model+w.Effort, s) }) || w.Model == TrialToday && w.Media == (w.Width > 0) || w.Model == TrialToday && w != (ModelWay{Model: TrialToday, Media: w.Media, Again: w.Again, Width: w.Width, Texts: w.Texts}) {
		return w, fmt.Errorf("model %q: want MODEL[@EFFORT][+single][+media][+WIDTH][:TEXTS], today+media, today+about, today+seen, today+see or today+640", s)
	}
	return w, nil
}

// Name is how the trial's tables and its report call the way.
func (w ModelWay) Name() string {
	n := w.Model
	switch {
	case w.NoThink:
		n += "@nothink"
	case w.Effort != "":
		n += "@" + w.Effort
	}
	if w.Single {
		n += "+single"
	}
	if w.Media {
		n += TrialMedia + w.Again
	}
	if w.About {
		n += trialAbout
	}
	if w.Seen {
		n += TrialSeen
	}
	if w.Picture {
		n = TrialPictures
	}
	if w.See {
		n = TrialSee
	}
	if w.Width > 0 {
		n += "+" + strconv.Itoa(w.Width)
	}
	if w.Free {
		n += " (free)"
	}
	return n
}

// ModelTrial has several models read the same texts or pictures, today's
// twice. The requests are production's own, grouped and masked the same way,
// and the answers go through the same checks. What the models read is kept in
// the trial's tables alone. What it costs isn't part of the day's budget: the
// trial has its own limit, over all its runs.
type ModelTrial struct {
	P *Pipeline
	// Others answers for every model but today's. Own: it is a server of our
	// own, whose answers cost nothing.
	Others provider.Provider
	Own    bool
	Run    string
	// Pictures: the run reads pictures, not texts.
	Pictures bool
	// Picture asks about the pictures of a run's posts as production does, Seen
	// with each about its whole post, too (ModelWay.Picture, ModelWay.Seen).
	Picture, Seen []TrialQuestion
	// MaxUSD ends the trial once all runs together have cost this much.
	MaxUSD      float64
	Temperature float64

	// seen is what the run read in its posts' pictures itself, for About (nil:
	// what is stored counts).
	seen map[string]store.SeenPicture

	mu    sync.Mutex
	spent float64 // answered requests, and those under way at their estimate
}

// ErrTrialSpent: the trial's money is used up.
var ErrTrialSpent = errors.New("the trial's money is used up")

// TrialSample says which texts a new run reads: so many of each platform, on
// each route.
type TrialSample struct {
	Comments, Posts int
	PerPost         int
	Since           time.Time
	Seed            uint64
	// WithMedia: only texts of posts whose picture or video was read, half of
	// them of posts with little text of their own (LittleText). Comments and
	// Posts are then how many in all, as evenly as the platforms have them.
	WithMedia bool
	// Speech: only texts of posts with a video in which at least so many
	// letters are said, and none of a post that a run had before. They are drawn
	// as they come, so each platform has its own share of them (0: any text).
	Speech int
}

// LittleText: a post with fewer letters of its own says little without its
// picture or video.
const LittleText = 60

// TrialQuestion is one request of a trial: some texts, or one picture.
type TrialQuestion struct {
	Request int // its number in the run
	Route   string
	// Size is how many texts (or the one picture) it asks about, Out the
	// answer expected for all of them, in tokens, on the high side.
	Size, Out int
	// Build makes the request for a model, as production does.
	Build func(ctx context.Context, model string) (provider.Request, error)
	// Media makes the same request with what the post's pictures and videos
	// show (ModelWay.Media; nil for a picture).
	Media func(ctx context.Context, model string) (provider.Request, error)
	// Named is Media that asks about each name in a post's text, too
	// (trialNamed).
	Named func(ctx context.Context, model string) (provider.Request, error)
	// About asks only what the posts are about as a whole (ModelWay.About; nil
	// for comments and pictures).
	About func(ctx context.Context, model string) (provider.Request, error)
	// Narrow makes the same request with the picture at most so many pixels
	// wide (ModelWay.Width). A width is there only when the picture is wider
	// otherwise.
	Narrow map[int]func(ctx context.Context, model string) (provider.Request, error)
	// See makes the request that only perceives the picture (ModelWay.See), and
	// CheckSee reads its answer (nil for texts).
	See      func(ctx context.Context, model string) (provider.Request, error)
	CheckSee func(answer string) (readings map[string]any, dropped int)
	// SeeOut is Out for that request.
	SeeOut int
	// Loose is the schema that stands in the instructions when none is
	// enforced.
	Loose map[string]any
	// Check reads an answer as production does. It returns the readings by
	// content or media ID (none: not what was asked for), and how many
	// topics weren't on the list.
	Check func(answer string) (readings map[string]any, dropped int)
	// Picture: the picture it asks about, for who reads it without a request.
	Picture *TrialPicture
}

// TrialPicture is a picture of a trial, as a JPEG.
type TrialPicture struct {
	MediaID string
	JPEG    []byte
}

// TrialWriting begins the name of a way that gives a picture's writing and
// nothing else.
const TrialWriting = "writing:"

// Plan draws the run's texts, or finds those it has, and returns them as
// requests, without the texts that are gone since.
func (t *ModelTrial) Plan(ctx context.Context, c TrialSample) ([]TrialQuestion, error) {
	texts, err := t.P.Store.TrialTexts(ctx, t.Run)
	if err != nil {
		return nil, err
	}
	if len(texts) == 0 {
		if texts, err = t.draw(ctx, c); err != nil {
			return nil, err
		}
		if len(texts) == 0 {
			return nil, errors.New("no text to read: the AI read none that were published since then")
		}
		if err := t.P.Store.SaveTrialTexts(ctx, t.Run, texts); err != nil {
			return nil, err
		}
		if texts, err = t.P.Store.TrialTexts(ctx, t.Run); err != nil {
			return nil, err
		}
	}
	items, err := t.P.Store.TrialItems(ctx, texts)
	if err != nil {
		return nil, err
	}
	form, ask := t.P.Form(), t.P.tax.Load().text
	if slices.ContainsFunc(texts, func(x store.TrialText) bool { return x.Why != "" }) {
		// A person's comments go several posts at once, whatever
		// grouping.pack_items is, and the instructions say so.
		form.Threads = true
		ask = newTextAsk(t.P.Taxonomy(), form)
	}
	withMedia := form
	withMedia.CommentMedia, withMedia.PostMedia = true, true
	shown := newTextAsk(t.P.Taxonomy(), withMedia)
	withMedia.Named = true
	named := newTextAsk(t.P.Taxonomy(), withMedia)
	about := newTextAsk(t.P.Taxonomy(), prompt.Form{IDs: form.IDs, ShortNames: form.ShortNames, PostMedia: true, Whole: true})
	var out []TrialQuestion
	for i := 0; i < len(texts); {
		g, request := group{route: texts[i].Route}, texts[i].Request
		for ; i < len(texts) && texts[i].Request == request; i++ {
			if it, ok := items[texts[i].ContentID]; ok {
				g.items = append(g.items, it)
			}
		}
		if len(g.items) > 0 {
			out = append(out, t.question(g, request, ask, shown, named, about, form))
		}
	}
	return out, nil
}

// question asks about a request's texts, the way ask (of form) does, or the way
// shown does, with what the posts show, or named, about each name in a post too,
// or about, for what a post is about as a whole alone.
func (t *ModelTrial) question(g group, request int, ask, shown, named, about *textAsk, form prompt.Form) TrialQuestion {
	if g.route != core.RoutePost {
		named = shown
	}
	hashes := make([][]byte, len(g.items))
	for i := range g.items {
		hashes[i] = g.items[i].InputHash()
	}
	var want []int // the places an answer is asked for
	for i, lead := range leaders(g.route, g.items, hashes) {
		if lead == i {
			want = append(want, i)
		}
	}
	form.IDs = prompt.TopicIDsNone // they stand in the instructions already
	as := func(ask *textAsk) func(context.Context, string) (provider.Request, error) {
		return func(ctx context.Context, model string) (provider.Request, error) {
			b, err := t.P.buildAs(ctx, g, model, ask)
			return b.req, err
		}
	}
	q := TrialQuestion{Request: request, Route: g.route, Size: len(want), Out: trialOut * len(want),
		Build: as(ask), Media: as(shown), Named: as(named),
		Loose: prompt.TextSchema(t.P.Taxonomy(), g.route == core.RoutePost, form),
		Check: func(answer string) (map[string]any, int) {
			got, _, probs, err := prompt.ParseText(answer, want, t.P.Taxonomy(), t.P.Entities())
			if err != nil {
				return nil, 0
			}
			out := map[string]any{}
			for i, res := range got {
				out[g.items[i].ContentID] = res
			}
			return out, probs.InvalidTopics
		}}
	if g.route == core.RoutePost {
		q.About = func(ctx context.Context, model string) (provider.Request, error) {
			g := g
			if t.seen != nil {
				files := map[string][]store.PostMedia{}
				for _, it := range g.items {
					if s, ok := t.seen[it.ContentID]; ok {
						files[it.ContentID] = []store.PostMedia{s.PostMedia()}
					}
				}
				g.shows = t.P.showsIn(g.items, files)
			}
			b, err := t.P.buildAs(ctx, g, model, about)
			return b.req, err
		}
	}
	return q
}

// draw picks the texts and packs them as the routes do. The requests are
// numbered at random, so a model that reads only some of them gets every
// kind; so are the texts, for the reader's page.
func (t *ModelTrial) draw(ctx context.Context, c TrialSample) ([]store.TrialText, error) {
	var groups []group
	for _, r := range []struct {
		route string
		n     int
	}{{core.RouteComment, c.Comments}, {core.RoutePost, c.Posts}} {
		if r.n <= 0 {
			continue
		}
		var items []core.Item
		var err error
		switch {
		case c.Speech > 0:
			// The first n of all: no platform can have more than n of them.
			if items, err = t.P.Store.SampleTextsWithSpeech(ctx, r.route, c.Since, r.n, c.PerPost, c.Seed, c.Speech); len(items) > r.n {
				items = items[:r.n]
			}
		case c.WithMedia:
			items, err = t.withMedia(ctx, r.route, r.n, c)
		default:
			items, err = t.P.Store.SampleTextsEvenly(ctx, r.route, c.Since, r.n, c.PerPost, c.Seed)
		}
		if err != nil {
			return nil, err
		}
		cs := make([]store.Claimed, len(items))
		for i, it := range items {
			cs[i] = store.Claimed{Item: it, Route: r.route, Priority: core.PriorityNormal}
		}
		groups = append(groups, t.P.Groups(ctx, r.route, cs)...)
	}
	return numbered(groups, c.Seed), nil
}

// Take makes these posts the texts of a new run.
func (t *ModelTrial) Take(ctx context.Context, posts []core.Item, seed uint64) error {
	cs := make([]store.Claimed, len(posts))
	for i, it := range posts {
		cs[i] = store.Claimed{Item: it, Route: core.RoutePost, Priority: core.PriorityNormal}
	}
	return t.P.Store.SaveTrialTexts(ctx, t.Run, numbered(t.P.Groups(ctx, core.RoutePost, cs), seed))
}

// numbered are the texts of these requests, which and whose numbers are drawn
// at random (draw).
func numbered(groups []group, seed uint64) []store.TrialText {
	rnd := rand.New(rand.NewPCG(seed, 1)) // #nosec G404 -- a sample's order
	rnd.Shuffle(len(groups), func(i, j int) { groups[i], groups[j] = groups[j], groups[i] })
	var out []store.TrialText
	for i, g := range groups {
		hashes := make([][]byte, len(g.items))
		for j := range g.items {
			hashes[j] = g.items[j].InputHash()
		}
		// The same text twice has one answer (dedup.go): it counts once.
		for j, lead := range leaders(g.route, g.items, hashes) {
			if lead == j {
				out = append(out, store.TrialText{ContentID: g.items[j].ContentID, CreatedAt: g.items[j].CreatedAt, Route: g.route, Request: i + 1})
			}
		}
	}
	for i, place := range rnd.Perm(len(out)) {
		out[i].Place = place + 1
	}
	return out
}

// withMedia draws n texts of a route whose post shows something that was read,
// half of them of posts with little text of their own, each half as evenly as
// the platforms have them.
func (t *ModelTrial) withMedia(ctx context.Context, route string, n int, c TrialSample) ([]core.Item, error) {
	pool, err := t.P.Store.SampleTextsWithMedia(ctx, route, c.Since, 4*n, c.PerPost, c.Seed)
	if err != nil {
		return nil, err
	}
	var posts []string
	for _, it := range pool {
		if it.ThreadID != "" {
			posts = append(posts, it.ThreadID)
		}
	}
	slices.Sort(posts)
	around, err := t.P.Store.ItemsByID(ctx, slices.Compact(posts))
	if err != nil {
		return nil, err
	}
	// By platform, those with little text and those with more.
	little, more := map[string][]core.Item{}, map[string][]core.Item{}
	for _, it := range pool {
		in := more
		if textnorm.OwnLetters(PostTextOf(it, around)) < LittleText {
			in = little
		}
		in[it.Platform] = append(in[it.Platform], it)
	}
	out := inTurn(little, n/2)
	out = append(out, inTurn(more, n-len(out))...)
	return append(out, inTurn(little, n-len(out))...), nil
}

// PostTextOf is the text of the post that a text belongs to: its own, if it is
// one.
func PostTextOf(it core.Item, around map[string]core.Item) string {
	if it.Kind == core.KindPost {
		return it.Text
	}
	return around[it.ThreadID].Text
}

// inTurn takes n items from the lists, one of each in turn, off their fronts.
func inTurn(lists map[string][]core.Item, n int) []core.Item {
	var out []core.Item
	for some := true; some; {
		some = false
		for _, k := range slices.Sorted(maps.Keys(lists)) {
			if len(lists[k]) > 0 && len(out) < n {
				out, lists[k], some = append(out, lists[k][0]), lists[k][1:], true
			}
		}
	}
	return out
}

// TrialReads is what a way was asked about: so many requests, and for one with
// a width, how many of the pictures are wider otherwise, and how many of these
// have writing in them.
type TrialReads struct{ Asked, Wider, Written int }

// Reads says what a way is asked about, once today's model has read the run's
// pictures.
func (t *ModelTrial) Reads(ctx context.Context, w ModelWay, qs []TrialQuestion) (r TrialReads, err error) {
	if w.Width > 0 {
		all := w
		all.Texts = 0
		written, err := t.reads(ctx, all, qs, true)
		if err != nil {
			return r, err
		}
		r.Wider, r.Written = len(narrower(qs, w.Width)), len(written)
	}
	qs, err = t.reads(ctx, w, qs, true)
	r.Asked = len(qs)
	return r, err
}

// reads are the requests the way is asked about. Which pictures have writing in
// them is known once today's model has read them (read); before, every one that
// is wider otherwise may be one.
func (t *ModelTrial) reads(ctx context.Context, w ModelWay, qs []TrialQuestion, read bool) ([]TrialQuestion, error) {
	switch {
	case w.Seen:
		qs = t.Seen
	case w.Picture:
		qs = t.Picture
	case w.About:
		qs = slices.DeleteFunc(slices.Clone(qs), func(q TrialQuestion) bool { return q.About == nil })
	}
	if w.Width > 0 {
		qs = narrower(qs, w.Width)
		if read {
			written, err := t.P.Store.TrialPicturesWritten(ctx, t.Run, TrialToday, trialWritten)
			if err != nil {
				return nil, err
			}
			qs = slices.DeleteFunc(qs, func(q TrialQuestion) bool { return !written[q.Request] })
		}
	}
	return some(qs, w.Texts), nil
}

// narrower are the pictures that are wider otherwise, in a slice of their own.
func narrower(qs []TrialQuestion, width int) (out []TrialQuestion) {
	for _, q := range qs {
		if q.Narrow[width] != nil {
			out = append(out, q)
		}
	}
	return out
}

// some are the first requests that hold n texts together (0: all).
func some(qs []TrialQuestion, n int) []TrialQuestion {
	if n <= 0 {
		return qs
	}
	texts := 0
	for i, q := range qs {
		if texts += q.Size; texts >= n {
			return qs[:i+1]
		}
	}
	return qs
}

// passes is how often a way reads the texts: today's model twice, to see how
// far two equal readings differ.
func (w ModelWay) passes() int {
	if w.Name() == TrialToday || w.Picture {
		return 2
	}
	return 1
}

// Expected is what the requests not yet answered will cost, without help
// from a server's cache, and what every run has cost so far.
func (t *ModelTrial) Expected(ctx context.Context, ways []ModelWay, qs []TrialQuestion) (usd, spent float64, err error) {
	done, err := t.answered(ctx)
	if err != nil {
		return 0, 0, err
	}
	read := !slices.ContainsFunc(qs, func(q TrialQuestion) bool {
		_, ok := done[trialKey{TrialToday, 1, q.Request}]
		return !ok
	})
	for _, w := range ways {
		its, err := t.reads(ctx, w, qs, read)
		if err != nil {
			return 0, 0, err
		}
		for pass := 1; pass <= w.passes(); pass++ {
			for _, q := range its {
				if _, ok := done[trialKey{w.Name(), pass, q.Request}]; ok {
					continue
				}
				req, err := t.request(ctx, w, q)
				if err != nil {
					return 0, 0, err
				}
				if w.About && len(t.Picture) > 0 { // the pictures aren't read yet
					req.User += strings.Repeat(" ", 2*q.Size*t.P.Cfg.MediaContext.MaxChars)
				}
				usd += t.expected(w, req, q.out(w))
			}
		}
	}
	spent, err = t.P.Store.TrialSpend(ctx)
	return usd, spent, err
}

// out is the answer expected from a way, in tokens.
func (q TrialQuestion) out(w ModelWay) int {
	if w.See {
		return q.SeeOut
	}
	return q.Out
}

func (t *ModelTrial) expected(w ModelWay, req provider.Request, out int) float64 {
	if t.free(w) {
		return 0
	}
	schema, _ := json.Marshal(req.Schema)
	return t.P.Pricing.Estimate(req.Model, len(req.System)+len(schema), len(req.User), len(req.Images), out, false).MissUSD
}

// free reports whether the way's answers cost nothing.
func (t *ModelTrial) free(w ModelWay) bool { return t.Own && w.Model != TrialToday }

type trialKey struct {
	way           string
	pass, request int
}

// answered are the run's requests that need no further try, by outcome.
func (t *ModelTrial) answered(ctx context.Context) (map[trialKey]string, error) {
	rs, err := t.P.Store.TrialRequests(ctx, t.Run)
	if err != nil {
		return nil, err
	}
	out := map[trialKey]string{}
	for _, r := range rs {
		if r.Outcome != store.TrialError {
			out[trialKey{r.Way, r.Pass, r.Request}] = r.Outcome
		}
	}
	return out, nil
}

// Ask has every model read the requests, all models side by side; only who gets
// the pictures smaller, or is told what they show, waits until today's model has
// read them once. It goes on where a run stopped. It returns ErrTrialSpent when the money is used up;
// what was answered until then is kept.
func (t *ModelTrial) Ask(ctx context.Context, ways []ModelWay, qs []TrialQuestion) error {
	var err error
	if t.spent, err = t.P.Store.TrialSpend(ctx); err != nil {
		return err
	}
	done, err := t.answered(ctx)
	if err != nil {
		return err
	}
	today := func(w ModelWay) bool { return w.Name() == TrialToday }
	read := make(chan struct{}) // closed when today's model has read them once
	through := sync.OnceFunc(func() { close(read) })
	if !slices.ContainsFunc(ways, today) {
		through()
	}
	seen := make(chan struct{}) // closed when the posts' pictures were read once
	looked := sync.OnceFunc(func() { close(seen) })
	if !slices.ContainsFunc(ways, func(w ModelWay) bool { return w.Picture }) {
		looked()
	}
	told := sync.OnceValue(func() error {
		<-seen
		return t.takeSeen(ctx)
	})
	errs := make([]error, len(ways))
	var wg sync.WaitGroup
	for i, w := range ways {
		wg.Go(func() {
			if today(w) {
				defer through()
			}
			if w.Picture {
				defer looked()
			}
			if w.Width > 0 {
				<-read
			}
			if w.About {
				if errs[i] = told(); errs[i] != nil {
					return
				}
			}
			its, err := t.reads(ctx, w, qs, true)
			errs[i] = err
			for pass := 1; pass <= w.passes() && errs[i] == nil; pass++ {
				errs[i] = t.read(ctx, w, pass, its, done)
				if today(w) {
					through()
				}
				if w.Picture {
					looked()
				}
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// takeSeen has About told what the run itself read in its posts' pictures the
// first time, if it did: they aren't stored yet, or read anew since.
func (t *ModelTrial) takeSeen(ctx context.Context) error {
	rs, err := t.P.Store.TrialReadings(ctx, t.Run)
	if err != nil {
		return err
	}
	if seen := SeenFirst(rs); len(seen) > 0 {
		t.seen = seen
	}
	return nil
}

// SeenFirst is what a run read in its posts' pictures the first time as
// production does, by post.
func SeenFirst(rs []store.TrialReading) map[string]store.SeenPicture {
	out := map[string]store.SeenPicture{}
	for _, r := range rs {
		if r.Way == TrialPictures && r.Pass == 1 && r.Seen != nil {
			out[r.ContentID] = *r.Seen
		}
	}
	return out
}

// read has one model read the requests once. A model that can't give its
// first answers in the schema is asked without it from then on: that it
// can't is a result, and stays in the report.
func (t *ModelTrial) read(ctx context.Context, w ModelWay, pass int, qs []TrialQuestion, done map[trialKey]string) error {
	outcomes := make([]string, len(qs))
	until := time.Now().Add(trialTime)
	var failed atomic.Int64
	ask := func(i int) error {
		o, ok := done[trialKey{w.Name(), pass, qs[i].Request}]
		if !ok {
			if failed.Load() >= trialGiveUp || time.Now().After(until) {
				return errTrialGiveUp
			}
			var err error
			if o, err = t.ask(ctx, w, pass, qs[i]); err != nil {
				return err
			}
			if o == store.TrialError {
				failed.Add(1)
			}
		}
		outcomes[i] = o
		return nil
	}
	first := min(trialProbes, len(qs))
	if err := sideBySide(first, ask); err != nil {
		return err
	}
	if w.Model != TrialToday && !slices.Contains(outcomes[:first], store.TrialOK) {
		switch {
		case slices.Contains(outcomes[:first], store.TrialError):
			slog.Warn("analysis: a model on trial doesn't answer, left out for now", "model", w.Name())
			return nil
		case !w.Free:
			slog.Warn("analysis: a model on trial can't answer in the schema, asked without it", "model", w.Name(), "outcomes", outcomes[:first])
			w.Free = true
			return t.read(ctx, w, pass, qs, done)
		default:
			slog.Warn("analysis: a model on trial can't answer without the schema either", "model", w.Name(), "outcomes", outcomes[:first])
			return nil
		}
	}
	err := sideBySide(len(qs)-first, func(i int) error { return ask(first + i) })
	if errors.Is(err, errTrialGiveUp) && !errors.Is(err, ErrTrialSpent) && ctx.Err() == nil {
		slog.Warn("analysis: a model on trial fails too often or takes too long, left out for now", "model", w.Name(), "failed", failed.Load())
		return nil
	}
	return err
}

// sideBySide runs fn for 0 to n-1, several at once, and stops at an error.
func sideBySide(n int, fn func(int) error) error {
	next := make(chan int, n)
	for i := range n {
		next <- i
	}
	close(next)
	var wg sync.WaitGroup
	errs := make([]error, comparers)
	for c := range comparers {
		wg.Go(func() {
			for i := range next {
				if errs[c] = fn(i); errs[c] != nil {
					return
				}
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// request builds a request as production does, for the way's model.
func (t *ModelTrial) request(ctx context.Context, w ModelWay, q TrialQuestion) (provider.Request, error) {
	model := w.Model
	if model == TrialToday {
		model = t.P.Cfg.Routes[q.Route].Model
	}
	build := q.Build // for Seen and Picture, too: theirs ask nothing else
	if w.About {
		build = q.About
	}
	if w.Media {
		if build = q.Media; w.Again == trialNamed {
			build = q.Named
		}
		if build == nil {
			return provider.Request{}, fmt.Errorf("%s: a picture has no picture beside it", w.Name())
		}
	}
	if w.See {
		if build = q.See; build == nil {
			return provider.Request{}, fmt.Errorf("%s: a text has no picture to look at", w.Name())
		}
	}
	if w.Width > 0 {
		if build = q.Narrow[w.Width]; build == nil {
			return provider.Request{}, fmt.Errorf("%s: there is no smaller picture", w.Name())
		}
	}
	req, err := build(ctx, model)
	if err != nil {
		return req, err
	}
	req.ID = uuid.NewString()
	if w.Model == TrialToday {
		return req, nil
	}
	req.Effort, req.Thinking, req.NoThink, req.Temperature = w.Effort, "", w.NoThink, &t.Temperature
	if t.Own && (w.Effort == "" || w.Effort == "none") {
		req.Effort, req.Thinking = "", "off" // as a route on our own server says it
	}
	loose := q.Loose
	if w.Single {
		req.System, req.Schema, loose = prompt.SingleSystem(req.System), prompt.SingleSchema(req.Schema), prompt.SingleSchema(loose)
		req.MaxTokens = min(req.MaxTokens, singleOut+singleOutText*q.Size)
	}
	if w.Free {
		schema, err := json.Marshal(loose)
		if err != nil {
			return req, err
		}
		req.System += "\n\nAnswer with one JSON object and nothing else. It follows this JSON schema:\n" + string(schema)
		req.Schema, req.JSONObject = nil, true
	}
	return req, nil
}

// take sets the money for a request aside, if there is enough.
func (t *ModelTrial) take(usd float64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.spent+usd > t.MaxUSD {
		return false
	}
	t.spent += usd
	return true
}

// ask sends one request and keeps what came of it.
func (t *ModelTrial) ask(ctx context.Context, w ModelWay, pass int, q TrialQuestion) (string, error) {
	req, err := t.request(ctx, w, q)
	if err != nil {
		return "", err
	}
	aside := t.expected(w, req, q.out(w))
	if !t.take(aside) {
		return "", ErrTrialSpent
	}
	r := store.TrialRequest{Way: w.Name(), Pass: pass, Request: q.Request, Model: req.Model, Texts: q.Size}
	defer func() {
		t.mu.Lock()
		t.spent += r.CostUSD - aside
		t.mu.Unlock()
	}()
	actx, cancel := context.WithTimeout(ctx, trialWait)
	defer cancel()
	start := time.Now()
	var resp *provider.Response
	if w.Model == TrialToday {
		resp, err = t.P.Providers.Complete(actx, t.P.Cfg.Routes[q.Route].Provider, req)
	} else {
		resp, err = t.Others.Complete(actx, req)
	}
	r.LatencyMS = time.Since(start).Milliseconds()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	var readings map[string]any
	if err != nil {
		r.Outcome, r.Error = store.TrialError, trialReason(err)
		if pe := (*provider.Error)(nil); errors.As(err, &pe) && slices.Contains([]int{400, 413, 422}, pe.Status) {
			r.Outcome = store.TrialRejected
		}
		slog.Warn("analysis: a request to a model on trial failed", "model", r.Way, "outcome", r.Outcome)
	} else {
		r.Input, r.Cached, r.Output, r.Thinking = resp.Usage.InputTokens+resp.Usage.CacheWriteTokens, resp.Usage.CacheReadTokens, resp.Usage.OutputTokens, resp.ThinkingTokens
		if r.CostUSD = resp.CostUSD; r.CostUSD == 0 && !t.free(w) {
			r.CostUSD = t.P.Pricing.Cost(req.Model, resp.Usage, false)
		}
		switch {
		case resp.Refused:
			r.Outcome = store.TrialRefused
		case resp.Truncated:
			r.Outcome = store.TrialCutShort
		default:
			answer := resp.Text
			if w.Single {
				answer = prompt.FromSingle(answer)
			}
			check := q.Check
			if w.See {
				check = q.CheckSee
			}
			readings, r.InvalidTopics = check(answer)
			r.Answered, r.Outcome = len(readings), store.TrialOK
			if len(readings) == 0 {
				r.Outcome = store.TrialInvalid
			}
		}
	}
	return r.Outcome, t.P.Store.SaveTrialRequest(ctx, t.Run, r, readings, t.Pictures)
}

// trialReason is why a request failed, without the request: some servers
// repeat what they were sent.
func trialReason(err error) string {
	why, _, _ := strings.Cut(err.Error(), `"input"`)
	why = strings.Map(func(r rune) rune {
		if r < ' ' || r > '~' {
			return -1
		}
		return r
	}, why)
	return why[:min(len(why), 200)]
}
