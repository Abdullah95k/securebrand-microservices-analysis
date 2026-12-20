package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/faces"
)

// The benchmark reads a directory's images only, and prints timings and
// counts; an image the server can't read is counted, not fatal.
func TestFacesBench(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{"a.jpg": "face", "b.PNG": "none", "c.webp": "broken", "notes.txt": "skip me"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	imgs, err := readImages(dir)
	if err != nil || len(imgs) != 3 {
		t.Fatalf("%d images (%v)", len(imgs), err)
	}

	vec := make([]float32, faces.Dims)
	vec[0] = 1
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		res := map[string]any{"detector": faces.Detector, "embedder": faces.Embedder, "width": 640, "height": 480,
			"skipped": map[string]int{"small": 1}, "ms": map[string]float64{"decode": 2, "detect": 10, "embed": 8}}
		switch string(b) {
		case "face":
			res["found"] = 2
			res["faces"] = []map[string]any{{"box": []float32{10, 10, 80, 90}, "score": 0.95, "yaw": -0.1, "sharpness": 300,
				"vector": vec, "crop": []byte{0xFF, 0xD8, 0xFF}}}
		case "none":
			res["found"], res["skipped"] = 0, map[string]int{}
		default:
			w.WriteHeader(http.StatusUnsupportedMediaType)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "not an image"})
			return
		}
		_ = json.NewEncoder(w).Encode(res)
	}))
	defer srv.Close()
	c := faces.New(config.AnalysisFaces{URL: srv.URL, Timeout: 5 * time.Second, MinFacePx: 40, MinScore: 0.8, MaxYaw: 0.45,
		MaxFaces: 30, DetectMaxSide: 1280, CropQuality: 90})
	b := benchFaces(context.Background(), c, imgs, 2, 2)
	if b.requests != 6 || b.unreadable != 2 || len(b.latency) != 4 || b.found != 4 || b.kept != 2 || b.small != 2 {
		t.Fatalf("bench %+v", b)
	}
	out := b.report()
	for _, want := range []string{"images 3, requests 6 (ok 4, unreadable 2, refused 0, failed 0)", "faces per image: found 1.00, kept 0.50",
		"small 2", "short side px 80 / 80 / 80", "score 0.950 / 0.950 / 0.950", "|yaw| 0.100"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if pct([]float64{1, 2, 3, 4, 5}, 0.5) != 3 || pct([]float64{1, 2, 3, 4, 5}, 0.95) != 5 {
		t.Error("pct")
	}
}
