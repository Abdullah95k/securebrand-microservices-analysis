package vectors

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/embed"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
)

const (
	// lettersMost is how many letters one request has at most.
	lettersMost = 60_000
	// keepPaid is how much may be spent before it is written down.
	keepPaid = 0.01
	// refusedLeast and refusedShare: with more texts refused than both, it is
	// the requests that are wrong, not the texts.
	refusedLeast, refusedShare = 20, 0.01
	// recentMost is how many texts asked for lately are remembered at least.
	recentMost = 500_000
)

// waits are between the tries of a request (a test shortens them).
var waits = []time.Duration{time.Second, 3 * time.Second, 10 * time.Second, 30 * time.Second}

// errDayPaid: the day's money doesn't suffice for another request.
var errDayPaid = errors.New("the day's money is used up")

// part is a piece of a text that is to get its vector.
type part struct {
	key key
	piece
}

// work is one run's requests. They run side by side; what a page has got is
// kept once all of it is made, one page after the other.
type work struct {
	j     *Job
	day   time.Time
	seats chan struct{} // a request takes one
	pages chan *underWay
	done  chan struct{}

	mu       sync.Mutex
	err      error
	spent    float64 // today, all of it
	reserved float64 // of the requests under way
	paid     store.VectorPaid
	kept     store.VectorPaid // of paid, written down
	refused  int64
}

// underWay is a page whose requests are out.
type underWay struct {
	page
	wg sync.WaitGroup
}

func newRun(j *Job, day time.Time, spent float64) *work {
	r := &work{j: j, day: day, spent: spent, seats: make(chan struct{}, j.Cfg.AtOnce), pages: make(chan *underWay, pagesAhead), done: make(chan struct{})}
	go r.keep()
	return r
}

// start sends a page's texts that have no vector off, as places get free. false:
// ClickHouse can't be asked about them within this hour.
func (r *work) start(ctx context.Context, p page) (bool, error) {
	parts, ok, err := r.wanted(ctx, p)
	if err != nil || !ok {
		return false, err
	}
	p.texts = nil // no longer needed
	u := &underWay{page: p}
	reqs := requests(parts, r.j.Cfg.Batch)
	for i, req := range reqs {
		if !r.seat(ctx) {
			for _, rest := range reqs[i:] {
				r.j.asked.forget(rest)
			}
			break
		}
		u.wg.Add(1)
		go func() {
			defer func() { <-r.seats; u.wg.Done() }()
			if err := r.make(ctx, p.source, req); err != nil {
				r.fail(err)
			}
		}()
	}
	if r.failed() || ctx.Err() != nil {
		u.wg.Wait() // not all of it was asked for, so it isn't kept
		return false, ctx.Err()
	}
	r.pages <- u
	return true, nil
}

// seat waits for a free place; false: the run is over.
func (r *work) seat(ctx context.Context) bool {
	select {
	case r.seats <- struct{}{}:
	case <-ctx.Done():
		return false
	}
	if r.failed() {
		<-r.seats
		return false
	}
	return true
}

// wanted gives the pieces of a page's texts that need a vector, and notes them
// as asked for.
func (r *work) wanted(ctx context.Context, p page) ([]part, bool, error) {
	count := func(outcome string, n int) {
		ametrics.VectorsTexts.WithLabelValues(p.source.name, outcome).Add(float64(n))
	}
	words := make(map[key]string, len(p.texts))
	hashes := make([]string, 0, len(p.texts))
	none := 0
	for _, t := range p.texts {
		k := key{p.source.dims, t.Hash}
		if _, twice := words[k]; twice || r.j.asked.has(k) {
			continue
		}
		if !hasWords(t.Text) {
			none++
			continue
		}
		words[k] = t.Text
		hashes = append(hashes, t.Hash)
	}
	count("no_words", none)
	if len(hashes) == 0 {
		return nil, true, nil
	}
	var there map[string]bool
	ok, err := r.j.lookUp(ctx, p.source.dims, hashes, &there)
	if err != nil || !ok {
		return nil, false, err
	}
	count("there", len(there))
	var out []part
	for _, h := range hashes {
		if there[h] {
			continue
		}
		k := key{p.source.dims, h}
		r.j.asked.add(k)
		for _, pc := range pieces(words[k]) {
			pc.text = r.j.Outbound(pc.text)
			out = append(out, part{k, pc})
		}
	}
	return out, true, nil
}

// requests puts pieces together by their length, as those of one length go
// through the model together.
func requests(parts []part, most int) [][]part {
	length := func(p part) int { return utf8.RuneCountInString(p.text) }
	slices.SortStableFunc(parts, func(a, b part) int { return cmp.Compare(length(a), length(b)) })
	var out [][]part
	from, letters := 0, 0
	for i, p := range parts {
		n := length(p)
		if i > from && (i-from == most || letters+n > lettersMost) {
			out = append(out, parts[from:i])
			from, letters = i, 0
		}
		letters += n
	}
	if from < len(parts) {
		out = append(out, parts[from:])
	}
	return out
}

// make has the vectors of some pieces made, and publishes them. A text that the
// model refuses is found by halves, and left out.
func (r *work) make(ctx context.Context, s source, parts []part) error {
	if r.failed() {
		r.j.asked.forget(parts)
		return nil
	}
	err := r.ask(ctx, s, parts)
	var se *embed.StatusError
	if errors.As(err, &se) && (se.Status == http.StatusBadRequest || se.Status == http.StatusRequestEntityTooLarge || se.Status == http.StatusUnprocessableEntity) {
		if len(parts) > 1 {
			half := len(parts) / 2
			return errors.Join(r.make(ctx, s, parts[:half]), r.make(ctx, s, parts[half:]))
		}
		ametrics.VectorsTexts.WithLabelValues(s.name, "refused").Inc()
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.refused++; r.refused <= refusedLeast || float64(r.refused) <= refusedShare*float64(r.paid.Texts) {
			return nil
		}
		err = fmt.Errorf("the model refuses too many texts: %w", err)
	}
	if err != nil {
		r.j.asked.forget(parts)
	}
	return err
}

// ask sends one request, again after a pause when it fails for no fault of its
// own.
func (r *work) ask(ctx context.Context, s source, parts []part) error {
	texts := make([]string, len(parts))
	letters := 0
	for i, p := range parts {
		texts[i] = p.text
		letters += utf8.RuneCountInString(p.text)
	}
	most := r.usd(letters) // a token is about two letters
	var vecs [][]float32
	for try := 0; ; try++ {
		if !r.reserve(most) {
			return errDayPaid
		}
		began := time.Now()
		actx, cancel := context.WithTimeout(ctx, r.j.Cfg.Timeout)
		var tokens int
		var err error
		vecs, tokens, err = r.j.Embed(actx, s.dims, texts)
		late := err != nil && errors.Is(actx.Err(), context.DeadlineExceeded)
		cancel()
		if err == nil {
			ametrics.VectorsRequestSecs.WithLabelValues().Observe(time.Since(began).Seconds())
			ametrics.VectorsRequests.WithLabelValues("ok").Inc()
			if tokens == 0 {
				tokens = letters
			}
			if err := r.pay(ctx, most, store.VectorPaid{Requests: 1, Texts: int64(len(parts)), Tokens: int64(tokens), USD: r.usd(tokens)}); err != nil {
				return err
			}
			break
		}
		if late { // it may be on the bill
			if perr := r.pay(ctx, most, store.VectorPaid{Requests: 1, USD: most}); perr != nil {
				return perr
			}
		} else {
			r.unreserve(most)
		}
		var se *embed.StatusError
		final := errors.As(err, &se) && se.Status < 500 && se.Status != http.StatusTooManyRequests && se.Status != http.StatusRequestTimeout
		if final || try == len(waits) || ctx.Err() != nil {
			ametrics.VectorsRequests.WithLabelValues("failed").Inc()
			return err
		}
		ametrics.VectorsRequests.WithLabelValues("again").Inc()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(waits[try]):
		}
	}
	if len(vecs) != len(parts) {
		return fmt.Errorf("%d vectors for %d texts", len(vecs), len(parts))
	}
	now := r.j.Now()
	out := make([]Vector, 0, len(parts))
	whole := 0
	for i, p := range parts {
		if len(vecs[i]) != s.dims {
			return fmt.Errorf("a vector of %d values, not %d", len(vecs[i]), s.dims)
		}
		v := Vector{Hash: p.key.hash, Piece: p.n, Pieces: p.of, Start: p.start, End: p.end, Model: r.j.Cfg.Name, Values: embed.Short(vecs[i], s.dims), MadeAt: now}
		if !slices.ContainsFunc(v.Values, func(x int8) bool { return x != 0 }) { // it points nowhere
			ametrics.VectorsTexts.WithLabelValues(s.name, "refused").Inc()
			continue
		}
		out = append(out, v)
		if p.n == 1 {
			whole++
		}
	}
	if err := r.j.Publish(ctx, out); err != nil {
		return fmt.Errorf("vectors not published: %w", err)
	}
	ametrics.VectorsTexts.WithLabelValues(s.name, "made").Add(float64(whole))
	return nil
}

func (r *work) usd(tokens int) float64 { return float64(tokens) * r.j.Price / 1e6 }

// reserve sets a request's money aside; false: today has too little left.
func (r *work) reserve(usd float64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.spent+r.reserved+usd > r.j.Cfg.DailyUSD {
		return false
	}
	r.reserved += usd
	return true
}

func (r *work) unreserve(usd float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reserved -= usd
}

// pay counts what a request cost, in place of what was set aside for it.
func (r *work) pay(ctx context.Context, reserved float64, p store.VectorPaid) error {
	ametrics.VectorsTokens.WithLabelValues().Add(float64(p.Tokens))
	ametrics.VectorsCostUSD.WithLabelValues().Add(p.USD)
	r.mu.Lock()
	r.reserved -= reserved
	r.spent += p.USD
	r.paid.Requests += p.Requests
	r.paid.Texts += p.Texts
	r.paid.Tokens += p.Tokens
	r.paid.USD += p.USD
	due := r.paid.USD-r.kept.USD >= keepPaid
	r.mu.Unlock()
	if due {
		return r.write(ctx)
	}
	return nil
}

// write keeps what was paid since the last time.
func (r *work) write(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := store.VectorPaid{Requests: r.paid.Requests - r.kept.Requests, Texts: r.paid.Texts - r.kept.Texts,
		Tokens: r.paid.Tokens - r.kept.Tokens, USD: math.Max(r.paid.USD-r.kept.USD, 0)}
	if p.Requests == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := r.j.Store.AddVectorPaid(ctx, r.day, r.j.Cfg.Name, p); err != nil {
		return err
	}
	r.kept = r.paid
	ametrics.VectorsSpent.Set(r.spent)
	return nil
}

// keep writes down how far each page's source is once the page is made, in
// their order. After a failure nothing more is kept: the next run looks those
// texts up again, and what was made of them is there then.
func (r *work) keep() {
	defer close(r.done)
	for u := range r.pages {
		u.wg.Wait()
		if r.failed() {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := r.j.Store.SaveVectorSource(ctx, u.after); err != nil {
			r.fail(err)
		}
		cancel()
	}
}

// end waits for what is under way, and gives the run's failure.
func (r *work) end(ctx context.Context) error {
	close(r.pages)
	<-r.done
	if err := r.write(ctx); err != nil {
		r.fail(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// fail ends the run: no request is begun any more. Another failure takes the
// place of a day whose money is used up.
func (r *work) fail(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err == nil || errors.Is(r.err, errDayPaid) && !errors.Is(err, errDayPaid) {
		r.err = err
	}
}

func (r *work) failed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err != nil
}

func (r *work) sum() store.VectorPaid {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.paid
}

func (r *work) spentNow() float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.spent
}

// lookUp asks ClickHouse which texts have their vector.
func (j *Job) lookUp(ctx context.Context, dims int, hashes []string, there *map[string]bool) (bool, error) {
	return j.hour.ask(j.Now(), j.Cfg.RowsPerHour, func(rows uint64, read *atomic.Uint64) (err error) {
		*there, err = j.arch.WithVector(ctx, dims, j.Cfg.Name, hashes, rows, read)
		return err
	})
}

// key is a text and its vector's length.
type key struct {
	dims int
	hash string
}

// recent remembers the texts asked for lately: a vector takes some time to
// reach ClickHouse, and many comments have the same words.
type recent struct {
	mu       sync.Mutex
	now, old map[key]struct{}
}

func (r *recent) has(k key) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, a := r.now[k]
	_, b := r.old[k]
	return a || b
}

func (r *recent) add(k key) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.now == nil || len(r.now) >= recentMost {
		r.old, r.now = r.now, make(map[key]struct{})
	}
	r.now[key{k.dims, strings.Clone(k.hash)}] = struct{}{}
}

func (r *recent) forget(parts []part) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range parts {
		delete(r.now, p.key)
		delete(r.old, p.key)
	}
}
