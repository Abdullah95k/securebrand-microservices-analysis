package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/faces"
)

// facesCmd: the face server (REQ-028), which needs only the server, not
// the database or Kafka; and the actions on faces, groups and known people
// (F3b, face_actions.go), which need the database.
//
//	faces health [--url U]
//	faces bench --dir D [--url U] [--repeat N] [--concurrency C]
//	faces person-add|link|define|merge|merge-persons|move|not-a-face|unlink|accept|reject|seed|erase-person|undo ... --by NAME
//	faces proposals|show|log ...
//	faces calibrate [--embedder E] [--pairs N]
//	faces compare [--sample S] [--faces N] [--people FILE] [--url U] [--wait D]
func facesCmd(args []string) error {
	if len(args) == 0 {
		return errors.New("faces: health, bench, " + faceActionsUsage)
	}
	sub, args := args[0], args[1:]
	if sub == "compare" {
		return faceCompareCmd(args)
	}
	if sub != "health" && sub != "bench" {
		return faceActionsCmd(sub, args)
	}
	fs := flag.NewFlagSet("faces "+sub, flag.ExitOnError)
	u := fs.String("url", "", "the face server (default analysis.faces.url)")
	var dir *string
	var repeat, conc *int
	switch sub {
	case "health":
	case "bench":
		dir = fs.String("dir", "", "a directory of images (JPEG, PNG, WebP, BMP, TIFF); read, never changed")
		repeat = fs.Int("repeat", 3, "send every image this many times")
		conc = fs.Int("concurrency", 1, "requests at once")
	default:
		return fmt.Errorf("faces: unknown %q: health or bench", sub)
	}
	cfg := config.MustLoadFromFlags(fs, args)
	fc := cfg.Analysis.Faces
	if *u != "" {
		fc.URL = *u
	}
	if fc.URL == "" {
		return errors.New("faces: no server: give --url or set analysis.faces.url")
	}
	c := faces.New(fc)
	ctx := context.Background()
	det, emb, err := c.Health(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("face server up: %s and %s\n", det, emb)
	if sub == "health" {
		return nil
	}
	if *dir == "" {
		return errors.New("faces bench: --dir is required")
	}
	imgs, err := readImages(*dir)
	if err != nil {
		return err
	}
	if len(imgs) == 0 {
		return fmt.Errorf("faces bench: no images in %s", *dir)
	}
	b := benchFaces(ctx, c, imgs, max(*repeat, 1), max(*conc, 1))
	fmt.Print(b.report())
	return nil
}

var imageExts = map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".webp": true, ".bmp": true, ".tif": true, ".tiff": true}

// readImages reads the directory's image files (not its subdirectories).
func readImages(dir string) ([][]byte, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out [][]byte
	for _, e := range ents {
		if e.IsDir() || !imageExts[strings.ToLower(filepath.Ext(e.Name()))] {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name())) // #nosec G304 G703 -- the operator's own directory
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}

// bench is what one benchmark measured: timings and counts only, nothing
// about any face.
type bench struct {
	images, requests                      int
	unreadable, refused, failed           int
	wall                                  time.Duration
	latency                               []float64 // ms per request, as the client saw it
	decode, detect, embed                 []float64 // the server's own ms
	found, kept                           int
	small, turned, overLimit, blurred     int
	score, yaw, sharpness, quality, sizes []float64 // kept faces
}

func benchFaces(ctx context.Context, c *faces.Client, imgs [][]byte, repeat, conc int) *bench {
	b := &bench{images: len(imgs)}
	jobs := make(chan []byte)
	var mu sync.Mutex
	var wg sync.WaitGroup
	start := time.Now()
	for range conc {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for img := range jobs {
				t0 := time.Now()
				r, err := c.Detect(ctx, img)
				ms := float64(time.Since(t0).Microseconds()) / 1000
				mu.Lock()
				b.add(r, err, ms)
				mu.Unlock()
			}
		}()
	}
	for range repeat {
		for _, img := range imgs {
			jobs <- img
		}
	}
	close(jobs)
	wg.Wait()
	b.wall = time.Since(start)
	return b
}

func (b *bench) add(r *faces.Result, err error, ms float64) {
	b.requests++
	switch {
	case errors.Is(err, faces.ErrUnreadable):
		b.unreadable++
		return
	case errors.Is(err, faces.ErrRefused):
		b.refused++
		return
	case err != nil:
		b.failed++
		return
	}
	b.latency = append(b.latency, ms)
	b.decode = append(b.decode, r.Millis.Decode)
	b.detect = append(b.detect, r.Millis.Detect)
	b.embed = append(b.embed, r.Millis.Embed)
	b.found += r.Found
	b.kept += len(r.Faces)
	b.small += r.Skipped.Small
	b.turned += r.Skipped.Turned
	b.overLimit += r.Skipped.OverLimit
	b.blurred += r.Skipped.Blurred
	for _, f := range r.Faces {
		b.score = append(b.score, float64(f.Score))
		b.yaw = append(b.yaw, math.Abs(float64(f.Yaw)))
		b.sharpness = append(b.sharpness, float64(f.Sharpness))
		b.quality = append(b.quality, float64(f.Quality()))
		b.sizes = append(b.sizes, float64(min(f.Box[2], f.Box[3])))
	}
}

// report is the benchmark's summary: timings and counts.
func (b *bench) report() string {
	var w strings.Builder
	ok := len(b.latency)
	fmt.Fprintf(&w, "images %d, requests %d (ok %d, unreadable %d, refused %d, failed %d) in %.1fs: %.1f images/s\n",
		b.images, b.requests, ok, b.unreadable, b.refused, b.failed, b.wall.Seconds(), float64(b.requests)/max(b.wall.Seconds(), 1e-9))
	if ok == 0 {
		return w.String()
	}
	fmt.Fprintf(&w, "ms per image: %s\n", spread(b.latency, "%.1f"))
	fmt.Fprintf(&w, "server ms: decode %s; detect %s; align and embed %s\n",
		spread(b.decode, "%.1f"), spread(b.detect, "%.1f"), spread(b.embed, "%.1f"))
	n := float64(ok)
	fmt.Fprintf(&w, "faces per image: found %.2f, kept %.2f; not kept: small %d, turned %d, over the limit %d, blurred %d\n",
		float64(b.found)/n, float64(b.kept)/n, b.small, b.turned, b.overLimit, b.blurred)
	if b.kept == 0 {
		return w.String()
	}
	fmt.Fprintf(&w, "kept faces (p10 / p50 / p90): short side px %s; score %s; |yaw| %s; sharpness %s; quality %s\n",
		deciles(b.sizes, "%.0f"), deciles(b.score, "%.3f"), deciles(b.yaw, "%.3f"), deciles(b.sharpness, "%.0f"), deciles(b.quality, "%.3f"))
	return w.String()
}

// spread is "p50 X, p95 Y, max Z".
func spread(v []float64, f string) string {
	s := sorted(v)
	return fmt.Sprintf("p50 "+f+", p95 "+f+", max "+f, pct(s, 0.5), pct(s, 0.95), s[len(s)-1])
}

// deciles is "p10 / p50 / p90".
func deciles(v []float64, f string) string {
	s := sorted(v)
	return fmt.Sprintf(f+" / "+f+" / "+f, pct(s, 0.1), pct(s, 0.5), pct(s, 0.9))
}

func sorted(v []float64) []float64 {
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	return s
}

// pct is the p-th quantile of sorted values (nearest rank).
func pct(s []float64, p float64) float64 {
	return s[int(math.Round(p*float64(len(s)-1)))]
}
