package media_test

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/draw"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/config"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/provider/fake"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/store"
	"github.com/makiuchi-d/gozxing"
	"github.com/makiuchi-d/gozxing/qrcode"
)

// qrPNG is a white picture with a code side pixels wide in its corner.
func qrPNG(t *testing.T, text string, w, h, side int) []byte {
	t.Helper()
	m, err := qrcode.NewQRCodeWriter().Encode(text, gozxing.BarcodeFormat_QR_CODE, side, side, nil)
	if err != nil {
		t.Fatal(err)
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), image.White, image.Point{}, draw.Src)
	draw.Draw(img, m.Bounds().Add(image.Pt(20, 20)), m, image.Point{}, draw.Src)
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// requests collects what the model is asked.
func requests(fp *fake.Provider) *[]provider.Request {
	var out []provider.Request
	fp.Fail = func(r provider.Request) error { out = append(out, r); return nil }
	return &out
}

func storedQR(t *testing.T, st *store.Store, id string) []core.QRCode {
	t.Helper()
	var raw []byte
	if err := st.DB.QueryRow(context.Background(), `SELECT result FROM analysis.media_analyses WHERE media_id = $1`, id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var r core.MediaResult
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	return r.QRCodes
}

// An image's codes are read at its full size (at the size the model gets,
// this one is too small), stored without the password, and what the model
// is asked stays the same. A profile picture's aren't read, and with the
// switch off none are.
func TestWorkerReadsQRCodes(t *testing.T) {
	ctx := context.Background()
	wifi := qrPNG(t, "WIFI:T:WPA;S:Cafe Baghdad;P:hidden-word;;", 4000, 3000, 160)
	asked := map[bool]string{}
	for _, on := range []bool{true, false} {
		st, w, fp, objs := setupWith(t, func(c *config.Analysis) { c.Media.QR.Enabled = on })
		asks := requests(fp)
		objs["b/img"], objs["b/pp"] = wifi, wifi
		if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{job("img", "photo"), job("pp", "profile_pic")}, "analysis"); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, err := w.Once(ctx); err != nil {
				t.Fatal(err)
			}
		}
		var want []core.QRCode
		if on {
			want = []core.QRCode{{Kind: core.QRWiFi, Content: "Cafe Baghdad", Withheld: true}}
		}
		if got := storedQR(t, st, "img"); !slices.Equal(got, want) {
			t.Errorf("on %v: %+v, want %+v", on, got, want)
		}
		if got := storedQR(t, st, "pp"); len(got) != 0 {
			t.Errorf("on %v: profile picture: %+v", on, got)
		}
		if len(*asks) != 2 {
			t.Fatalf("%d requests", len(*asks))
		}
		for _, r := range *asks {
			asked[on] += r.System + r.User
			for _, img := range r.Images {
				asked[on] += string(img.Data)
			}
			if bytes.Contains([]byte(r.System+r.User), []byte("hidden-word")) {
				t.Error("the password went to the model")
			}
		}
	}
	if asked[true] != asked[false] {
		t.Error("the model is asked something else with QR codes on")
	}
}

// A code in a video, too small in the frames the model gets, is read from
// the larger ones, with the time it is first seen.
func TestWorkerReadsQRCodesInVideo(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	ctx, dir := context.Background(), t.TempDir()
	const link = "https://example.iq/offer"
	for name, b := range map[string][]byte{"a.png": pngBytes(t, 1280, 720), "b.png": qrPNG(t, link, 1280, 720, 110)} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Two seconds without the code, then four with it.
	clip := filepath.Join(dir, "clip.mp4")
	if out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-loop", "1", "-t", "2", "-i", filepath.Join(dir, "a.png"),
		"-loop", "1", "-t", "4", "-i", filepath.Join(dir, "b.png"), "-filter_complex", "[0:v][1:v]concat=n=2:v=1,fps=10,format=yuv420p",
		"-c:v", "libx264", clip).CombinedOutput(); err != nil { // #nosec G204 -- fixed arguments
		t.Skipf("cannot generate a test video: %v %s", err, out)
	}
	video, err := os.ReadFile(clip) // #nosec G304 -- our temp dir
	if err != nil {
		t.Fatal(err)
	}
	st, w, fp, objs := setupWith(t, func(c *config.Analysis) { c.Media.QR.Enabled = true })
	asks := requests(fp)
	objs["b/vid"] = video
	if _, err := st.InsertMediaJobs(ctx, []*core.MediaJob{job("vid", "video")}, "analysis"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	got := storedQR(t, st, "vid")
	if len(got) != 1 || got[0].Content != link || got[0].Domain != "example.iq" || got[0].FrameMS < 2000 || got[0].FrameMS > 4000 {
		t.Fatalf("codes %+v", got)
	}
	for _, img := range (*asks)[0].Images {
		if c, _, err := image.DecodeConfig(bytes.NewReader(img.Data)); err != nil || c.Width != 512 {
			t.Errorf("the model's frames: %+v %v, want 512 wide as before", c, err)
		}
	}
}
