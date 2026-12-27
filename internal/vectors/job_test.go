package vectors

import (
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-contracts/conformance"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/archive"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/embed"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/testenv"
)

func hash(text string) string { h := md5.Sum([]byte(text)); return string(h[:]) }

type record struct {
	col               archive.TextColumn
	platform, id      string
	text              string
	observed, written time.Time
}

// world is a ClickHouse, a model and a Kafka in one.
type world struct {
	t       *testing.T
	records []record
	cost    uint64 // rows a question reads
	now     time.Time

	mu       sync.Mutex
	made     map[string][]Vector // by "dims text"
	asked    map[string]int      // texts sent to the model
	requests int
	answer   func(texts []string) error // what the model says to a request
	publish  error
}

func (w *world) CheckTexts(context.Context, archive.TextColumn, int) error { return nil }

func (w *world) FirstText(_ context.Context, c archive.TextColumn) (first time.Time, _ error) {
	for _, r := range w.records {
		if r.col == c && (first.IsZero() || r.observed.Before(first)) {
			first = r.observed
		}
	}
	return first, nil
}

func (w *world) read(rows uint64, read *atomic.Uint64) error {
	read.Add(min(w.cost, rows))
	if w.cost > rows {
		return archive.ErrTooManyRows
	}
	return nil
}

func (w *world) TextsWritten(_ context.Context, c archive.TextColumn, win archive.Window, after string, n int, rows uint64, read *atomic.Uint64) ([]archive.HashedText, error) {
	var out []archive.HashedText
	for _, r := range w.records {
		h := archive.HashedText{Hash: hash(r.text), Text: r.text}
		if r.col == c && !r.written.Before(win.From) && r.written.Before(win.Until) && h.Hash > after && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	slices.SortFunc(out, func(a, b archive.HashedText) int { return strings.Compare(a.Hash, b.Hash) })
	return out[:min(n, len(out))], w.read(rows, read)
}

func (w *world) TextsAfter(_ context.Context, c archive.TextColumn, month time.Time, platform, after string, n int, rows uint64, read *atomic.Uint64) (out []archive.HashedText, last string, more bool, _ error) {
	rs := slices.Clone(w.records)
	slices.SortStableFunc(rs, func(a, b record) int { return strings.Compare(a.id, b.id) })
	for _, r := range rs {
		if r.col != c || r.platform != platform || r.id <= after || r.observed.Format("200601") != month.Format("200601") {
			continue
		}
		if len(out) == n {
			return out, last, true, w.read(rows, read)
		}
		out, last = append(out, archive.HashedText{Hash: hash(r.text), Text: r.text}), r.id
	}
	return out, "", false, w.read(rows, read)
}

func (w *world) WithVector(_ context.Context, dims int, model string, hashes []string, rows uint64, read *atomic.Uint64) (map[string]bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	pieces := map[string]int{}
	for _, vs := range w.made {
		for _, v := range vs {
			if len(v.Values) == dims && v.Model == model {
				pieces[v.Hash]++
				if pieces[v.Hash] == v.Pieces {
					pieces[v.Hash] = 1 << 20
				}
			}
		}
	}
	out := map[string]bool{}
	for _, h := range hashes {
		if pieces[h] >= 1<<20 {
			out[h] = true
		}
	}
	return out, w.read(rows, read)
}

func (w *world) embed(ctx context.Context, dims int, texts []string) ([][]float32, int, error) {
	w.mu.Lock()
	w.requests++
	for _, t := range texts {
		w.asked[t]++
	}
	answer := w.answer
	w.mu.Unlock()
	if answer != nil {
		if err := answer(texts); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				<-ctx.Done()
				return nil, 0, ctx.Err()
			}
			return nil, 0, err
		}
	}
	out := make([][]float32, len(texts))
	for i, t := range texts {
		out[i] = make([]float32, dims)
		if t != "pointless" {
			out[i][len(t)%dims] = 1
		}
	}
	return out, 10 * len(texts), nil
}

func (w *world) take(_ context.Context, vs []Vector) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.publish != nil {
		return w.publish
	}
	for _, v := range vs {
		if _, m := v.Event(); conformance.TextVector(m, conformance.Options{Production: true}) != nil {
			w.t.Errorf("against the contract: %v", conformance.TextVector(m, conformance.Options{Production: true}))
		}
		for _, r := range w.records {
			if hash(r.text) == v.Hash {
				k := fmt.Sprint(len(v.Values), " ", r.text)
				w.made[k] = append(w.made[k], v)
				break
			}
		}
	}
	return nil
}

// texts are those with a vector, each once ("dims text").
func (w *world) texts() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for k := range w.made {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func newWorld(t *testing.T) (*world, *Job) {
	t.Helper()
	db := testenv.Postgres(t)
	st := store.New(db, time.UTC)
	if err := store.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	page, pause := pageTexts, waits
	pageTexts, waits = 3, []time.Duration{0, 0}
	t.Cleanup(func() { pageTexts, waits = page, pause })
	w := &world{t: t, now: time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC), made: map[string][]Vector{}, asked: map[string]int{}}
	j := &Job{Store: st, Price: 1, Open: func(context.Context) (Archive, error) { return w, nil }, Embed: w.embed, Publish: w.take,
		Outbound: func(s string) string { return s }, Now: func() time.Time { return w.now },
		Cfg: config.AnalysisVectors{Enabled: true, Name: "qwen3-embedding-8b", Dims: 8, CommentDims: 4, Posts: true, Media: true, Comments: true, Older: true,
			Every: 10 * time.Minute, Batch: 2, AtOnce: 3, Timeout: time.Second, DailyUSD: 100, RowsPerHour: 1e9}}
	return w, j
}

func (w *world) add(c archive.TextColumn, platform, id, text string, observed, written time.Time) {
	w.records = append(w.records, record{c, platform, platform + ":x:" + id, text, observed, written})
}

func (w *world) run(j *Job) {
	w.t.Helper()
	if err := j.Run(context.Background()); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) want(texts ...string) {
	w.t.Helper()
	slices.Sort(texts)
	if got := w.texts(); !slices.Equal(got, texts) {
		w.t.Fatalf("with a vector: %q, want %q", got, texts)
	}
}

func TestJob(t *testing.T) {
	w, j := newWorld(t)
	before, lastYear := w.now.Add(-time.Hour), w.now.AddDate(-1, 0, 0)
	long := strings.Repeat("هذا سطر طويل من نص منطوق يتكرر هنا كثيرا جدا. ", 100)
	w.add(archive.PostTexts, "fb", "1", "a post", before, before)
	w.add(archive.PostTexts, "yt", "1", "an old post", lastYear, before)
	w.add(archive.ImageTexts, "ig", "1", "in the picture", before, before)
	w.add(archive.DescriptionTexts, "ig", "1", "what it shows", before, before)
	w.add(archive.TranscriptTexts, "tt", "1", long, before, before)
	for i := range 8 {
		w.add(archive.CommentTexts, "tt", fmt.Sprint(i), fmt.Sprint("comment ", i), before.AddDate(0, -i%3, 0), before)
	}
	w.add(archive.CommentTexts, "fb", "1", "comment 1", before, before) // the same words
	w.add(archive.CommentTexts, "fb", "2", "a post", before, before)    // a post's words: another length
	w.add(archive.CommentTexts, "fb", "3", "@ali_99 ❤️", before, before)
	w.add(archive.CommentTexts, "fb", "4", "pointless", before, before)
	older := []string{"8 a post", "8 an old post", "8 in the picture", "8 what it shows", "8 " + long, "4 a post"}
	for i := range 8 {
		older = append(older, fmt.Sprint("4 comment ", i))
	}
	w.run(j)
	w.want(older...)
	for text, n := range w.asked {
		if n != 1 && text != "a post" && len(text) < 100 {
			t.Errorf("%q asked for %d times", text, n)
		}
	}
	if vs := w.made["8 "+long]; len(vs) != 4 || vs[0].Pieces != 4 || vs[0].End <= 0 {
		t.Errorf("a long text: %d pieces", len(vs))
	}
	if v := w.made["4 a post"][0]; v.Start != 0 || v.End != 0 || v.Piece != 1 || v.Pieces != 1 || !v.MadeAt.Equal(w.now) || slices.Max(v.Values) != 127 {
		t.Errorf("a whole text: %+v", v)
	}
	if _, usd, err := j.Store.VectorDay(context.Background(), w.now); err != nil || math.Abs(usd-18*10/1e6) > 1e-9 {
		t.Errorf("paid %v, %v", usd, err)
	}

	// What is written from then on is looked at every ten minutes, some
	// minutes later; more than fits in one page, and one from last year.
	n := w.requests
	w.run(j)
	if w.requests != n {
		t.Errorf("%d requests with nothing new", w.requests-n)
	}
	var fresh []string
	for i := range 7 {
		text := fmt.Sprint("new ", i)
		w.add(archive.CommentTexts, "ig", fmt.Sprint("n", i), text, w.now, w.now.Add(time.Minute))
		fresh = append(fresh, "4 "+text)
	}
	w.add(archive.PostTexts, "fb", "0", "late", lastYear, w.now.Add(5*time.Minute))
	w.add(archive.PostTexts, "fb", "2", "just now", w.now, w.now.Add(14*time.Minute))
	w.now = w.now.Add(15 * time.Minute)
	w.run(j)
	w.want(append(slices.Clone(older), append(fresh, "8 late")...)...)
	// After a longer pause it goes on from there, also in a new process.
	w.now = w.now.Add(5 * time.Hour)
	w.run(&Job{Store: j.Store, Cfg: j.Cfg, Open: j.Open, Embed: j.Embed, Price: j.Price, Outbound: j.Outbound, Publish: j.Publish, Now: j.Now})
	w.want(append(slices.Clone(older), append(fresh, "8 late", "8 just now")...)...)
	if w.asked["late"] != 1 {
		t.Error("made twice")
	}
}

// TestJobSlowAnswer: one slow answer holds up no other, and how far the job is
// waits for it.
func TestJobSlowAnswer(t *testing.T) {
	w, j := newWorld(t)
	j.Cfg.Batch, j.Cfg.Timeout = 1, time.Minute
	before := w.now.Add(-time.Hour)
	for i := range 10 {
		w.add(archive.CommentTexts, "tt", fmt.Sprint(i), fmt.Sprint("comment ", i), before, before)
	}
	free := make(chan struct{})
	w.answer = func(texts []string) error {
		if texts[0] == "comment 0" {
			<-free
		}
		return nil
	}
	done := make(chan error)
	go func() { done <- j.Run(context.Background()) }()
	for deadline := time.Now().Add(20 * time.Second); len(w.texts()) < 9; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("only %q made beside the slow one", w.texts())
		}
	}
	at, err := j.Store.OpenVectorSource(context.Background(), "comments", j.Cfg.Name, 4, w.now)
	if err != nil || at.After != "" || at.OldDone {
		t.Errorf("kept before the slow one was made: %+v, %v", at, err)
	}
	close(free)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if at, _ = j.Store.OpenVectorSource(context.Background(), "comments", j.Cfg.Name, 4, w.now); !at.OldDone || len(w.texts()) != 10 {
		t.Errorf("at the end: %+v, %d made", at, len(w.texts()))
	}
}

func TestJobFailures(t *testing.T) {
	w, j := newWorld(t)
	before := w.now.Add(-time.Hour)
	var all []string
	for i := range 9 {
		w.add(archive.PostTexts, "tt", fmt.Sprint(i), fmt.Sprint("post ", i), before, before)
		all = append(all, fmt.Sprint("8 post ", i))
	}
	fail := func(status int) error { return &embed.StatusError{Status: status} }

	// Without a right key nothing is made, and the tries come less and less often.
	w.answer = func([]string) error { return fail(401) }
	if err := j.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "1m0s") {
		t.Fatalf("with a wrong key: %v", err)
	}
	n := w.requests
	w.run(j)
	if w.requests != n {
		t.Error("asked again at once")
	}
	w.now = w.now.Add(time.Minute)
	if err := j.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "2m0s") {
		t.Fatalf("the second try: %v", err)
	}

	// Kafka away: the vectors are lost, and made again.
	w.now = w.now.Add(2 * time.Minute)
	w.answer, w.publish = nil, errors.New("no broker")
	if err := j.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "no broker") {
		t.Fatalf("without Kafka: %v", err)
	}
	w.publish = nil

	// Every first try fails, one way or another; one text is refused always.
	w.now = w.now.Add(4 * time.Minute)
	seen, late := map[string]bool{}, false
	w.asked = map[string]int{}
	j.Cfg.Timeout = 100 * time.Millisecond
	w.answer = func(texts []string) error {
		if slices.Contains(texts, "post 4") {
			return fail(400)
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if k := strings.Join(texts, ","); !seen[k] {
			seen[k] = true
			if !late {
				late = true
				return context.DeadlineExceeded
			}
			return fail(429)
		}
		return nil
	}
	_, paid, _ := j.Store.VectorDay(context.Background(), w.now)
	w.run(j)
	w.want(slices.DeleteFunc(all, func(s string) bool { return s == "8 post 4" })...)
	at, err := j.Store.OpenVectorSource(context.Background(), "posts", j.Cfg.Name, 8, w.now)
	if err != nil || !at.OldDone {
		t.Errorf("a refused text holds the job up: %+v, %v", at, err)
	}
	// The one that took too long may be on the bill: its letters are counted.
	if _, usd, err := j.Store.VectorDay(context.Background(), w.now); err != nil || usd-paid < 85/1e6 || usd-paid > 95/1e6 {
		t.Errorf("paid %v, %v", (usd-paid)*1e6, err)
	}
}

func TestJobRefusesAll(t *testing.T) {
	w, j := newWorld(t)
	pageTexts = 100
	before := w.now.Add(-time.Hour)
	for i := range 60 {
		w.add(archive.PostTexts, "tt", fmt.Sprintf("%02d", i), fmt.Sprint("post ", i), before, before)
	}
	w.answer = func([]string) error { return &embed.StatusError{Status: 422} }
	if err := j.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "refuses too many") {
		t.Fatalf("all refused: %v", err)
	}
	if at, err := j.Store.OpenVectorSource(context.Background(), "posts", j.Cfg.Name, 8, w.now); err != nil || at.OldDone {
		t.Errorf("went on: %+v, %v", at, err)
	}
}

// TestJobMoney: the day's limit holds, older texts leave some of it to new
// ones, and the next day goes on.
func TestJobMoney(t *testing.T) {
	w, j := newWorld(t)
	j.Cfg.Batch, j.Cfg.DailyUSD = 1, 1000/1e6 // 100 texts
	before := w.now.Add(-time.Hour)
	for i := range 200 {
		w.add(archive.PostTexts, "tt", fmt.Sprintf("%03d", i), fmt.Sprintf("post %03d", i), before, before)
	}
	w.run(j)
	older := len(w.texts())
	if older < 85 || older > 95 {
		t.Fatalf("%d older ones made", older)
	}
	for i := range 3 {
		w.add(archive.PostTexts, "tt", fmt.Sprint("n", i), fmt.Sprint("new ", i), w.now, w.now.Add(time.Minute))
	}
	w.now = w.now.Add(15 * time.Minute)
	w.run(j)
	if n := len(w.texts()); n != older+3 || w.asked["new 0"] != 1 {
		t.Fatalf("%d made after %d older ones and 3 new", n, older)
	}
	for i := range 30 {
		w.add(archive.PostTexts, "tt", fmt.Sprint("m", i), fmt.Sprint("later ", i), w.now, w.now.Add(time.Minute))
	}
	w.now = w.now.Add(15 * time.Minute)
	w.run(j)
	n := len(w.texts())
	if n > 100 {
		t.Fatalf("%d made with the day's money", n)
	}
	asked := w.requests
	w.now = w.now.Add(time.Hour)
	w.run(j)
	if w.requests != asked {
		t.Error("asked with the money used up")
	}
	if _, usd, err := j.Store.VectorDay(context.Background(), w.now); err != nil || usd > j.Cfg.DailyUSD+1e-12 {
		t.Errorf("paid %v, %v", usd, err)
	}
	for range 3 {
		w.now = w.now.Add(24 * time.Hour)
		w.run(j)
	}
	if n := len(w.texts()); n != 233 {
		t.Errorf("%d made in four days", n)
	}
	for text, n := range w.asked {
		if n > 1 {
			t.Errorf("%q asked for %d times", text, n)
		}
	}
}

func TestJobRowsAnHour(t *testing.T) {
	w, j := newWorld(t)
	j.Cfg.RowsPerHour, w.cost = 100, 30
	j.Cfg.Media, j.Cfg.Comments = false, false
	before := w.now.Add(-time.Hour)
	for i := range 6 {
		w.add(archive.PostTexts, "fb", fmt.Sprint(i), fmt.Sprint("post ", i), before, before)
	}
	w.run(j) // two questions a page: one page, and the next one's texts
	if n := len(w.texts()); n != 3 {
		t.Fatalf("%d made in the first hour", n)
	}
	w.now = w.now.Add(30 * time.Minute)
	w.run(j)
	if n := len(w.texts()); n != 3 {
		t.Fatalf("%d made half an hour later", n)
	}
	for range 4 {
		w.now = w.now.Add(time.Hour)
		w.run(j)
	}
	if n := len(w.texts()); n != 6 {
		t.Errorf("%d made in the end", n)
	}
	w.cost = 200
	w.now = w.now.Add(time.Hour)
	if err := j.Run(context.Background()); !errors.Is(err, archive.ErrTooManyRows) {
		t.Errorf("a question above a whole hour's rows: %v", err)
	}
}

func TestRequests(t *testing.T) {
	var parts []part
	for _, n := range []int{5, 40_000, 3, 30_000, 4, 1} {
		parts = append(parts, part{piece: piece{text: strings.Repeat("a", n)}})
	}
	var got [][]int
	for _, r := range requests(parts, 3) {
		var ls []int
		for _, p := range r {
			ls = append(ls, len(p.text))
		}
		got = append(got, ls)
	}
	if fmt.Sprint(got) != "[[1 3 4] [5 30000] [40000]]" {
		t.Errorf("requests of %v letters", got)
	}
}
