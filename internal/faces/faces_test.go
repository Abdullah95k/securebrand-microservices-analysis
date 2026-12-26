package faces

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"golang.org/x/image/draw"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
)

// unit is a normalised vector pointing along axis i.
func unit(i int) []float32 {
	v := make([]float32, Dims)
	v[i] = 1
	return v
}

var jpegMagic = []byte{0xFF, 0xD8, 0xFF, 0xE0}

func answer() map[string]any {
	return map[string]any{
		"detector": Detector, "embedder": Embedder, "width": 800, "height": 600, "found": 3,
		"skipped": map[string]int{"small": 1, "turned": 0, "over_limit": 0, "blurred": 1},
		"faces": []map[string]any{{
			"box": []float32{100, 120, 200, 220}, "landmarks": [][]float32{{160, 200}, {240, 200}, {200, 250}, {170, 290}, {230, 290}},
			"score": 0.97, "yaw": 0.05, "roll": 1.5, "sharpness": 250, "vector": unit(3), "crop": jpegMagic,
		}},
		"ms": map[string]float64{"decode": 3, "detect": 9, "embed": 8},
	}
}

func fake(t *testing.T, status int, body any, seen func(*http.Request, []byte)) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if seen != nil {
			seen(r, b)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	c := New(config.AnalysisFaces{URL: srv.URL + "/", Timeout: 5 * time.Second, MinFacePx: 40, MinScore: 0.8, MaxYaw: 0.45,
		MaxFaces: 30, DetectMaxSide: 1280, CropQuality: 90})
	return c
}

func TestDetect(t *testing.T) {
	c := fake(t, 200, answer(), func(r *http.Request, b []byte) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/faces" || string(b) != "image bytes" {
			t.Errorf("%s %s with %q", r.Method, r.URL.Path, b)
		}
		q := r.URL.Query()
		for k, want := range map[string]string{"min_face_px": "40", "min_score": "0.8", "max_yaw": "0.45", "min_sharpness": "0",
			"max_faces": "30", "det_max_side": "1280", "crop_quality": "90"} {
			if q.Get(k) != want {
				t.Errorf("%s=%q, want %q", k, q.Get(k), want)
			}
		}
	})
	r, err := c.Detect(context.Background(), []byte("image bytes"))
	if err != nil {
		t.Fatal(err)
	}
	if r.Width != 800 || r.Found != 3 || r.Skipped != (Skips{Small: 1, Blurred: 1}) || len(r.Faces) != 1 || r.Millis.Detect != 9 {
		t.Fatalf("result %+v", r)
	}
	f := r.Faces[0]
	if f.Box != [4]float32{100, 120, 200, 220} || f.Landmarks[2] != [2]float32{200, 250} || !bytes.Equal(f.Crop, jpegMagic) {
		t.Errorf("face %+v", f)
	}
	// 0.97, fully sharp, turned a twelfth of the way to the limit.
	if q := f.Quality(); math.Abs(float64(q)-0.97*(1-0.05/0.6)) > 1e-4 {
		t.Errorf("quality %v", q)
	}
	if s := Similarity(f.Vector, unit(3)); s != 1 {
		t.Errorf("similarity with itself %v", s)
	}
	if s := Similarity(f.Vector, unit(4)); s != 0 {
		t.Errorf("similarity with another %v", s)
	}
}

func TestQuality(t *testing.T) {
	for _, c := range []struct {
		f    Face
		want float32
	}{
		{Face{Score: 0.9, Sharpness: 500}, 0.9},
		{Face{Score: 0.9, Sharpness: 50}, 0.45},
		{Face{Score: 0.9, Sharpness: 500, Yaw: -0.3}, 0.45},
		{Face{Score: 0.9, Sharpness: 500, Yaw: 0.9}, 0},
	} {
		if got := c.f.Quality(); math.Abs(float64(got-c.want)) > 1e-5 {
			t.Errorf("%+v: %v, want %v", c.f, got, c.want)
		}
	}
}

func TestDetectErrors(t *testing.T) {
	ctx := context.Background()
	if _, err := fake(t, 415, map[string]string{"error": "not an image"}, nil).Detect(ctx, []byte("x")); !errors.Is(err, ErrUnreadable) {
		t.Errorf("415: %v", err)
	}
	for _, st := range []int{400, 413} {
		if _, err := fake(t, st, map[string]string{"error": "max_faces: want 1 to 1000"}, nil).Detect(ctx, []byte("x")); !errors.Is(err, ErrRefused) {
			t.Errorf("%d: %v", st, err)
		}
	}
	_, err := fake(t, 500, map[string]string{"error": "analysis failed"}, nil).Detect(ctx, []byte("x"))
	if err == nil || errors.Is(err, ErrRefused) || errors.Is(err, ErrUnreadable) {
		t.Errorf("500: %v", err)
	}
	// Answers that can't be stored as they are.
	for name, spoil := range map[string]func(map[string]any){
		"model":  func(a map[string]any) { a["embedder"] = "arcface" },
		"dims":   func(a map[string]any) { a["faces"].([]map[string]any)[0]["vector"] = make([]float32, 64) },
		"norm":   func(a map[string]any) { v := unit(1); v[2] = 1; a["faces"].([]map[string]any)[0]["vector"] = v },
		"crop":   func(a map[string]any) { a["faces"].([]map[string]any)[0]["crop"] = []byte("PNG") },
		"box":    func(a map[string]any) { a["faces"].([]map[string]any)[0]["box"] = []float32{1, 1, 0, 5} },
		"found":  func(a map[string]any) { a["found"] = 0 },
		"width":  func(a map[string]any) { a["width"] = 0 },
		"broken": func(a map[string]any) { a["faces"] = "none" },
	} {
		a := answer()
		spoil(a)
		_, err := fake(t, 200, a, nil).Detect(ctx, []byte("x"))
		if err == nil || errors.Is(err, ErrRefused) || errors.Is(err, ErrUnreadable) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestHealth(t *testing.T) {
	c := fake(t, 200, map[string]any{"status": "ok", "detector": Detector, "embedder": Embedder, "dims": 128}, func(r *http.Request, _ []byte) {
		if r.URL.Path != "/healthz" {
			t.Errorf("path %s", r.URL.Path)
		}
	})
	d, e, err := c.Health(context.Background())
	if err != nil || d != Detector || e != Embedder {
		t.Errorf("%q %q %v", d, e, err)
	}
	if _, _, err := fake(t, 503, map[string]string{"error": "loading"}, nil).Health(context.Background()); err == nil {
		t.Error("503 taken as healthy")
	}
}

// TestServer checks the real face server with its real models: CI's images
// job starts the analysis-faces image and gives a public-domain portrait
// with one face (NASA's, shipped with scikit-image). Skipped without
// SB_TEST_FACES_URL and SB_TEST_FACES_IMAGE.
func TestServer(t *testing.T) {
	u, path := os.Getenv("SB_TEST_FACES_URL"), os.Getenv("SB_TEST_FACES_IMAGE")
	if u == "" || path == "" {
		t.Skip("SB_TEST_FACES_URL and SB_TEST_FACES_IMAGE not set")
	}
	ctx := context.Background()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	src, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	c := New(config.AnalysisFaces{URL: u, Timeout: time.Minute, MinFacePx: 40, MinScore: 0.8, MaxYaw: 0.45, MaxFaces: 30,
		DetectMaxSide: 1280, CropQuality: 90})
	if d, e, err := c.Health(ctx); err != nil || d != Detector || e != Embedder {
		t.Fatalf("health: %q %q %v", d, e, err)
	}

	// One face, kept, as its PNG.
	r, err := c.Detect(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	b := src.Bounds()
	if r.Width != b.Dx() || r.Height != b.Dy() || len(r.Faces) != 1 {
		t.Fatalf("%dx%d, %d faces kept of %d found, skipped %+v", r.Width, r.Height, len(r.Faces), r.Found, r.Skipped)
	}
	face := r.Faces[0]
	if face.Score < 0.8 || face.Box[0] < 0 || face.Box[1] < 0 || face.Box[0]+face.Box[2] > float32(b.Dx())+1 || face.Box[2] < 40 {
		t.Errorf("face %v score %v", face.Box, face.Score)
	}
	crop, err := jpeg.Decode(bytes.NewReader(face.Crop))
	if err != nil || crop.Bounds().Dx() != 112 || crop.Bounds().Dy() != 112 {
		t.Fatalf("crop: %v %v", crop.Bounds(), err)
	}
	t.Logf("face %v score %.3f yaw %.3f roll %.1f sharpness %.0f quality %.3f; server ms %+v",
		face.Box, face.Score, face.Yaw, face.Roll, face.Sharpness, face.Quality(), r.Millis)

	same := func(name string, img image.Image, min float32) {
		t.Helper()
		r, err := c.Detect(ctx, encodeJPEG(t, img))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(r.Faces) != 1 {
			t.Fatalf("%s: %d faces kept of %d found, skipped %+v", name, len(r.Faces), r.Found, r.Skipped)
		}
		s := Similarity(face.Vector, r.Faces[0].Vector)
		t.Logf("%s: similarity %.3f", name, s)
		if s < min {
			t.Errorf("%s: similarity %.3f, want at least %.3f", name, s, min)
		}
	}
	// The same face again, as a JPEG; three times as large (detected on a
	// copy, embedded at full size); mirrored. OpenCV's own threshold for
	// "the same person" with SFace is 0.363.
	same("as a JPEG", src, 0.9)
	same("3x", scale(src, 3), 0.7)
	same("mirrored", mirror(src), 0.363)

	// A quarter of the size: the face is under min_face_px, counted, not
	// kept.
	r, err = c.Detect(ctx, encodeJPEG(t, scale(src, 0.25)))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Faces) != 0 || (r.Found > 0 && r.Skipped.Small < 1) {
		t.Errorf("small: %d kept of %d found, skipped %+v", len(r.Faces), r.Found, r.Skipped)
	}
	// No face in a plain picture.
	plain := image.NewRGBA(image.Rect(0, 0, 640, 480))
	for y := 0; y < 480; y++ {
		for x := 0; x < 640; x++ {
			plain.Set(x, y, color.RGBA{uint8(x / 3), uint8(y / 2), 128, 255})
		}
	}
	if r, err = c.Detect(ctx, encodePNG(t, plain)); err != nil || r.Found != 0 {
		t.Errorf("plain: %+v %v", r, err)
	}
	// Not an image.
	if _, err := c.Detect(ctx, []byte("not an image")); !errors.Is(err, ErrUnreadable) {
		t.Errorf("not an image: %v", err)
	}
	// A setting out of range is refused by the server too.
	bad := *c
	bad.Params.MaxFaces = 0
	if _, err := bad.Detect(ctx, raw); !errors.Is(err, ErrRefused) {
		t.Errorf("max_faces 0: %v", err)
	}
}

func scale(src image.Image, k float64) image.Image {
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, int(float64(b.Dx())*k), int(float64(b.Dy())*k)))
	draw.CatmullRom.Scale(dst, dst.Bounds(), src, b, draw.Src, nil)
	return dst
}

func mirror(src image.Image) image.Image {
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	for y := 0; y < b.Dy(); y++ {
		for x := 0; x < b.Dx(); x++ {
			dst.Set(b.Dx()-1-x, y, src.At(b.Min.X+x, b.Min.Y+y))
		}
	}
	return dst
}

func encodeJPEG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func encodePNG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestCompareServer checks the comparison's server (D-133) with today's
// real model, beside the live one: from the crop the live server gave, it
// gives the live vector again. CI's images job runs both. Skipped without
// SB_TEST_FACES_COMPARE_URL and the two of TestServer.
func TestCompareServer(t *testing.T) {
	live, side, path := os.Getenv("SB_TEST_FACES_URL"), os.Getenv("SB_TEST_FACES_COMPARE_URL"), os.Getenv("SB_TEST_FACES_IMAGE")
	if live == "" || side == "" || path == "" {
		t.Skip("SB_TEST_FACES_URL, SB_TEST_FACES_COMPARE_URL and SB_TEST_FACES_IMAGE not set")
	}
	ctx := context.Background()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	r, err := New(config.AnalysisFaces{URL: live, Timeout: time.Minute, MinFacePx: 40, MinScore: 0.8, MaxYaw: 0.45, MaxFaces: 30,
		DetectMaxSide: 1280, CropQuality: 90}).Detect(ctx, raw)
	if err != nil || len(r.Faces) != 1 {
		t.Fatalf("the live server: %v", err)
	}
	c := &Compare{URL: side, HTTP: &http.Client{Timeout: time.Minute}}
	models, err := c.Models(ctx)
	if err != nil {
		t.Fatal(err)
	}
	v, err := c.Embed(ctx, r.Faces[0].Crop, models)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range models {
		n := Similarity(v.Vectors[m], v.Vectors[m])
		t.Logf("%s: %d values, %.1f ms", m, len(v.Vectors[m]), v.Millis[m])
		if n < 0.999 || n > 1.001 {
			t.Errorf("%s: a vector of length %.3f", m, n)
		}
	}
	if s := Similarity(v.Vectors[Embedder], r.Faces[0].Vector); s < 0.98 {
		t.Errorf("today's model from the stored crop: %.3f alike to the live vector", s)
	}
	// Every model knows the same face again in a darker, coarser copy.
	img, err := jpeg.Decode(bytes.NewReader(r.Faces[0].Crop))
	if err != nil {
		t.Fatal(err)
	}
	dark := image.NewRGBA(img.Bounds())
	draw.Draw(dark, dark.Bounds(), img, img.Bounds().Min, draw.Src)
	for i := range dark.Pix {
		if i%4 != 3 {
			dark.Pix[i] = uint8(int(dark.Pix[i]) * 3 / 4)
		}
	}
	var copied bytes.Buffer
	if err := jpeg.Encode(&copied, dark, &jpeg.Options{Quality: 50}); err != nil {
		t.Fatal(err)
	}
	again, err := c.Embed(ctx, copied.Bytes(), models)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range models {
		if s := Similarity(v.Vectors[m], again.Vectors[m]); s < 0.8 {
			t.Errorf("%s: a darker copy is %.3f alike", m, s)
		}
	}
	if _, err := c.Embed(ctx, raw, models); !errors.Is(err, ErrUnreadable) {
		t.Errorf("a whole picture: %v, want ErrUnreadable", err)
	}
}
