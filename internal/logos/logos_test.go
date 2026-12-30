package logos

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"
	"time"
)

func unit(vs ...float64) []float32 {
	var n float64
	for _, v := range vs {
		n += v * v
	}
	out := make([]float32, len(vs))
	for i, v := range vs {
		out[i] = float32(v / math.Sqrt(n))
	}
	return out
}

func TestGroup(t *testing.T) {
	a, b, c := unit(1, 0, 0), unit(1, 0.2, 0), unit(0, 0, 1)
	got := Group([][]float32{c, a, b, unit(1, 0.1, 0)}, 0.9)
	if len(got) != 2 || !slices.Equal(got[0], []int{1, 2, 3}) || !slices.Equal(got[1], []int{0}) {
		t.Fatalf("groups %v", got)
	}
	if got := Group(nil, 0.5); len(got) != 0 {
		t.Fatalf("no fingerprints: %v", got)
	}
	// A chain: each like the next, the ends unlike. The average keeps the
	// ends apart.
	var chain [][]float32
	for i := range 6 {
		x := float64(i) * 0.45
		chain = append(chain, unit(math.Cos(x), math.Sin(x)))
	}
	if got := Group(chain, 0.85); len(got) != 3 {
		t.Fatalf("a chain gave %v", got)
	}
}

// TestGroupIsTheSlowWay: the shortcut (best) gives what looking at every
// pair each time gives.
func TestGroupIsTheSlowWay(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 20 {
		var vs [][]float32
		for range 60 {
			k := r.IntN(12)
			v := make([]float64, 12)
			v[k] = 2
			for i := range v {
				v[i] += r.NormFloat64() * 0.4
			}
			vs = append(vs, unit(v...))
		}
		got, want := Group(vs, 0.7), slowGroup(vs, 0.7)
		by := func(x, y []int) int { return x[0] - y[0] }
		slices.SortFunc(got, by)
		slices.SortFunc(want, by)
		if !slices.EqualFunc(got, want, slices.Equal[[]int]) {
			t.Fatalf("got  %v\nwant %v", got, want)
		}
	}
}

func slowGroup(vs [][]float32, line float64) [][]int {
	var gs [][]int
	for i := range vs {
		gs = append(gs, []int{i})
	}
	for {
		best, x, y := -2.0, 0, 0
		for i := range gs {
			for j := range i {
				var s float64
				for _, a := range gs[i] {
					for _, b := range gs[j] {
						s += float64(Likeness(vs[a], vs[b]))
					}
				}
				if s /= float64(len(gs[i]) * len(gs[j])); s > best {
					best, x, y = s, j, i
				}
			}
		}
		if best < line {
			return gs
		}
		gs[x] = append(gs[x], gs[y]...)
		slices.Sort(gs[x])
		gs = slices.Delete(gs, y, y+1)
	}
}

func TestFind(t *testing.T) {
	status, answer, query := http.StatusOK, "", ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			return
		}
		query = r.URL.RawQuery
		if b, _ := io.ReadAll(r.Body); string(b) != "picture" {
			t.Errorf("sent %q", b)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	defer srv.Close()
	c := &Client{URL: srv.URL, MinScore: 0.06, MaxPlaces: 8}
	ctx := context.Background()
	if err := c.Wait(ctx, time.Second); err != nil {
		t.Fatal(err)
	}
	good := Result{Finder: "f", Embedder: "e", Width: 10, Height: 5,
		Places: []Place{{Box: [4]float32{1, 1, 2, 2}, Score: 0.5, Vector: unit(3, 4), Crop: []byte{0xFF, 0xD8, 1}}}}
	set := func(change func(*Result)) {
		r := good
		r.Places = slices.Clone(good.Places)
		change(&r)
		b, _ := json.Marshal(r)
		answer = string(b)
	}
	set(func(*Result) {})
	r, err := c.Find(ctx, []byte("picture"))
	if err != nil || len(r.Places) != 1 || r.Places[0].Score != 0.5 || query != "max_places=8&min_score=0.06" {
		t.Fatalf("%+v, %v, query %q", r, err, query)
	}
	for name, change := range map[string]func(*Result){
		"no model":    func(r *Result) { r.Embedder = "" },
		"long vector": func(r *Result) { r.Places[0].Vector = []float32{1, 1} },
		"no vector":   func(r *Result) { r.Places[0].Vector = nil },
		"no crop":     func(r *Result) { r.Places[0].Crop = []byte("x") },
		"empty box":   func(r *Result) { r.Places[0].Box[2] = 0 },
	} {
		set(change)
		if _, err := c.Find(ctx, []byte("picture")); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	status = http.StatusUnsupportedMediaType
	if _, err := c.Find(ctx, []byte("picture")); !errors.Is(err, ErrUnreadable) {
		t.Errorf("unreadable: %v", err)
	}
	status = http.StatusBadRequest
	if _, err := c.Find(ctx, []byte("picture")); !errors.Is(err, ErrRefused) {
		t.Errorf("refused: %v", err)
	}
	status = http.StatusInternalServerError
	if _, err := c.Find(ctx, []byte("picture")); err == nil || errors.Is(err, ErrRefused) || errors.Is(err, ErrUnreadable) {
		t.Errorf("failed: %v", err)
	}
}

// TestServer: the real models find an emblem in a public-domain portrait
// (NASA's, with its badge and flag); CI's images job runs it.
func TestServer(t *testing.T) {
	u, file := os.Getenv("SB_TEST_LOGOS_URL"), os.Getenv("SB_TEST_LOGOS_IMAGE")
	if u == "" || file == "" {
		t.Skip("SB_TEST_LOGOS_URL and SB_TEST_LOGOS_IMAGE not set")
	}
	img, err := os.ReadFile(file) // #nosec G304 G703 -- the test's own picture
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{URL: u}
	r, err := c.Find(context.Background(), img)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range r.Places {
		t.Logf("%.3f at %v", p.Score, p.Box)
	}
	t.Logf("%s, %s: %.0f ms finding, %.0f ms for %d fingerprints", r.Finder, r.Embedder, r.Millis.Find, r.Millis.Embed, len(r.Places))
	if len(r.Places) == 0 || r.Places[0].Score < 0.1 || len(r.Places[0].Vector) != 256 {
		t.Fatalf("%d places", len(r.Places))
	}
}
