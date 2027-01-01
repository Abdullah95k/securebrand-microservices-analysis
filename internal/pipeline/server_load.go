package pipeline

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/prompt"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
)

// ServerLoad measures how much a server of our own reads: requests as the
// comments' route sends them, but about comments made up here (no text of
// anybody goes along), so many at once. Or requests as the pictures' route
// sends them, about Pictures. Nothing is stored.
type ServerLoad struct {
	P               *Pipeline
	Provider, Model string
	// Comments is how many a request holds.
	Comments int
	// SkipEmpty: the answers leave out the fields with nothing to say, whatever
	// analysis.answers.skip_empty is.
	SkipEmpty bool
	Seed      uint64
	// Pictures: one a request, each used once, since a server knows a picture
	// again; the levels take them one after another.
	Pictures []TrialQuestion
	used     int
}

// LoadLevel is what ServerLoad measured with so many requests at once.
type LoadLevel struct {
	AtOnce, Requests, Failed int
	// Asked is the comments (or pictures) of the requests answered, Unread
	// those of them without a readable answer.
	Asked, Unread int
	Usage         provider.Usage
	// PerSecond is the output tokens a second while every place was taken.
	PerSecond float64
	// Median and Slow are how long a request took: half of them, and 95 in 100,
	// were answered within it.
	Median, Slow time.Duration
	// Err is the last failure.
	Err error
}

// TokensEach is what an answer writes about a comment, or a picture.
func (l LoadLevel) TokensEach() float64 {
	if l.Asked == 0 {
		return 0
	}
	return float64(l.Usage.OutputTokens) / float64(l.Asked)
}

// PerDay is how many the server reads in a day at this pace.
func (l LoadLevel) PerDay() float64 {
	if t := l.TokensEach(); t > 0 {
		return l.PerSecond / t * (24 * time.Hour).Seconds()
	}
	return 0
}

// Check reports whether the test can run: only against a server of our own,
// since nobody else's is there to be loaded, and no money is spent.
func (l *ServerLoad) Check() error {
	switch {
	case !l.P.own(l.Provider):
		return fmt.Errorf("analysis.providers.%s is no server of our own (server: vllm)", l.Provider)
	case !l.P.Providers.Has(l.Provider):
		return fmt.Errorf("the provider %q isn't set up", l.Provider)
	case l.Model == "":
		return errors.New("name the model the server runs")
	case len(l.Pictures) == 0 && (l.Comments < 1 || l.Comments > l.P.Cfg.Grouping.MaxItems):
		return fmt.Errorf("a request holds 1 to %d comments", l.P.Cfg.Grouping.MaxItems)
	}
	return nil
}

// answered is one request's time and what it wrote.
type answered struct {
	start, end time.Time
	tokens     int
}

// loadRequest is one request of the test: how many it asks about, and how many
// of them an answer leaves without a reading.
type loadRequest struct {
	provider.Request
	size   int
	unread func(answer string) int
}

// comments are requests about made-up comments, the nth of a level.
func (l *ServerLoad) comments(atOnce int) func(ctx context.Context, n int) (loadRequest, error) {
	form := l.P.Form()
	form.SkipEmpty = form.SkipEmpty || l.SkipEmpty
	ask, tax, reg := newTextAsk(l.P.Taxonomy(), form), l.P.Taxonomy(), l.P.Entities()
	rc := l.P.Cfg.Routes[core.RouteComment]
	want := make([]int, l.Comments)
	for i := range want {
		want[i] = i
	}
	return func(_ context.Context, n int) (loadRequest, error) {
		rnd := rand.New(rand.NewPCG(l.Seed, uint64(atOnce)<<32|uint64(n))) //nolint:gosec // made-up comments, not a secret
		req := provider.Request{ID: uuid.NewString(), Model: l.Model, System: ask.system, Schema: ask.schema, SchemaName: "items",
			User: prompt.TextThreads(madeUp(rnd, l.Comments, form.Threads)), MaxTokens: rc.MaxTokens, Effort: rc.Effort, Thinking: rc.Thinking}
		return loadRequest{req, len(want), func(answer string) int {
			_, unread, _, _ := prompt.ParseText(answer, want, tax, reg)
			return len(unread)
		}}, nil
	}
}

// pictures are requests about the next pictures.
func (l *ServerLoad) pictures(requests int) (func(ctx context.Context, n int) (loadRequest, error), error) {
	from := l.used
	if left := len(l.Pictures) - from; left < requests {
		return nil, fmt.Errorf("%d pictures left for %d requests", left, requests)
	}
	l.used += requests
	return func(ctx context.Context, n int) (loadRequest, error) {
		q := l.Pictures[from+n]
		req, err := q.Build(ctx, l.Model)
		req.ID = uuid.NewString()
		return loadRequest{req, 1, func(answer string) int {
			if r, _ := q.Check(answer); len(r) == 0 {
				return 1
			}
			return 0
		}}, err
	}, nil
}

// Level sends requests requests, atOnce of them at a time. It doesn't wait for
// the provider's own limit (analysis.providers.<name>.concurrent).
func (l *ServerLoad) Level(ctx context.Context, atOnce, requests int) (LoadLevel, error) {
	out := LoadLevel{AtOnce: atOnce, Requests: requests}
	if err := l.Check(); err != nil {
		return out, err
	}
	if atOnce < 1 || requests < 1 {
		return out, errors.New("at least one request, one at a time")
	}
	prov, _ := l.P.Providers.Get(l.Provider)
	var build func(ctx context.Context, n int) (loadRequest, error)
	if len(l.Pictures) == 0 {
		build = l.comments(atOnce)
	} else {
		var err error
		if build, err = l.pictures(requests); err != nil {
			return out, err
		}
	}
	var mu sync.Mutex
	var times []answered
	next := make(chan int)
	var wg sync.WaitGroup
	for range atOnce {
		wg.Go(func() {
			for n := range next {
				req, err := build(ctx, n)
				a := answered{start: time.Now()}
				var resp *provider.Response
				if err == nil {
					resp, err = prov.Complete(ctx, req.Request)
				}
				a.end = time.Now()
				unread := 0
				if err == nil {
					a.tokens = resp.Usage.OutputTokens
					unread = req.unread(resp.Text)
				}
				mu.Lock()
				if err != nil {
					out.Failed, out.Err = out.Failed+1, err
				} else {
					out.Asked, out.Unread = out.Asked+req.size, out.Unread+unread
					out.Usage = out.Usage.Add(resp.Usage)
				}
				times = append(times, a)
				mu.Unlock()
			}
		})
	}
	for n := range requests {
		select {
		case next <- n:
		case <-ctx.Done():
		}
	}
	close(next)
	wg.Wait()
	out.PerSecond = pace(times)
	var took []time.Duration
	for _, a := range times {
		took = append(took, a.end.Sub(a.start))
	}
	slices.Sort(took)
	if n := len(took); n > 0 {
		out.Median, out.Slow = took[n/2], took[min(n-1, n*95/100)]
	}
	return out, ctx.Err()
}

// pace is the tokens a second from the first request's start to the last one's:
// until then every place was taken, and after it fewer and fewer are. A
// request's tokens count as written evenly over its time. Where all started
// together it is the whole time.
func pace(times []answered) float64 {
	if len(times) == 0 {
		return 0
	}
	first, last, end := times[0].start, times[0].start, times[0].end
	for _, a := range times {
		if a.start.Before(first) {
			first = a.start
		}
		if a.start.After(last) {
			last = a.start
		}
		if a.end.After(end) {
			end = a.end
		}
	}
	if last.Sub(first) < end.Sub(first)/4 { // one round only
		last = end
	}
	var tokens float64
	for _, a := range times {
		in := min(a.end.Sub(first), last.Sub(first)) - a.start.Sub(first)
		if took := a.end.Sub(a.start); in > 0 && took > 0 {
			tokens += float64(a.tokens) * in.Seconds() / took.Seconds()
		}
	}
	if s := last.Sub(first).Seconds(); s > 0 {
		return tokens / s
	}
	return 0
}

// The made-up posts and comments: sentences written for this test, with a place,
// a thing and a number drawn for each. Nobody's words and no real name.
var (
	madePages  = []string{"أخبار المدينة", "خدمات الحي", "سوق العائلة", "شباب الجامعة"}
	madePlaces = []string{"بغداد", "البصرة", "الموصل", "أربيل", "النجف", "كربلاء", "الناصرية", "الحلة", "كركوك", "الرمادي", "العمارة", "الديوانية"}
	madeThings = []string{"الكهرباء", "الماي", "الانترنت", "الشارع", "المستشفى", "المدرسة", "البنزين", "الرواتب", "التطبيق", "التوصيل", "الجسر", "المطعم"}
	madePosts  = []string{
		"إعلان: تبدأ أعمال صيانة %[2]s في %[1]s يوم غد ولمدة %[3]d ساعات، نعتذر عن الإزعاج.",
		"شنو رأيكم بخدمة %[2]s في %[1]s هذا الشهر؟ شاركونا تجربتكم بالتعليقات.",
		"افتتاح مشروع %[2]s الجديد في %[1]s بكلفة %[3]d مليون دينار وبحضور الأهالي.",
		"عرض خاص لأهالي %[1]s: خصم %[3]d بالمية على كل الطلبات لغاية نهاية الأسبوع.",
	}
	madeComments = []string{
		"والله %[2]s بـ%[1]s صارت كلش تعبانة، صار إلنا %[3]d أيام نعاني ومحد يسمعنا",
		"شكرا الكم، الخدمة هواي أحسن من قبل وعاشت ايدكم",
		"زين وشوكت توصل %[2]s لمنطقتنا؟ صار سنة وعدتونا",
		"كذب بكذب، نفس الحجي كل سنة وماكو شي يتغير",
		"هههههه إي هسه صدكنا، %[2]s وتشتغل؟ خلوها بالمتحف",
		"شكد السعر لو سمحتوا؟ وأكو توصيل لـ%[1]s؟",
		"الله يوفقكم ويحفظكم، خطوة حلوة لأهل %[1]s",
		"اتصلت %[3]d مرات ومحد رد عليه، هاي شنو خدمة هاي",
		"اني من %[1]s وعندنا %[2]s ممتازة الحمد لله",
		"ليش بس %[1]s؟ واحنا مو بشر؟",
		"للبيع بيت بـ%[1]s مساحة %[3]d متر، التواصل على الخاص",
		"❤️❤️❤️",
		"تم",
		"المسؤول لازم يتحاسب، فلوس الناس وين راحت",
		"جربته البارحة وكان كلش طيب بس التوصيل تأخر %[3]d دقيقة",
		"منو يگدر يساعدني، %[2]s مقطوعة من الصبح وعندي طفل مريض",
		"ما أنصح بيهم أبد، تعاملهم وياي كان سيء",
		"حبيبي هذا مو شغلهم، روح اسأل البلدية",
		"يارب الفرج على أهل %[1]s وعلى كل العراق",
		"%[2]s رجعت عدنا قبل %[3]d ساعات، شكرا للعمال التعبوا بهذا الحر",
	}
)

// madePerThread is how many of a request's comments answer to the same post,
// where a request holds several posts'.
const madePerThread = 4

// madeUp draws n comments on made-up posts: all on one, or a few each.
func madeUp(rnd *rand.Rand, n int, several bool) []prompt.Thread {
	pick := func(from []string) string { return from[rnd.IntN(len(from))] }
	fill := func(pattern string) string {
		if !strings.Contains(pattern, "%") {
			return pattern
		}
		// Every value is handed over; a pattern uses those it names.
		return strings.NewReplacer("%[1]s", pick(madePlaces), "%[2]s", pick(madeThings), "%[3]d", fmt.Sprint(2+rnd.IntN(60))).Replace(pattern)
	}
	per := n
	if several {
		per = madePerThread
	}
	var out []prompt.Thread
	for i := range n {
		if i%per == 0 {
			out = append(out, prompt.Thread{Context: prompt.Context{Page: pick(madePages), Post: fill(pick(madePosts))}})
		}
		t := &out[len(out)-1]
		t.Items = append(t.Items, prompt.ItemInput{I: i, Kind: core.KindComment, Text: fill(pick(madeComments)), ReplyTo: -1})
	}
	return out
}
