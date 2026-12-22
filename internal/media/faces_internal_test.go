package media

import (
	"bytes"
	"context"
	"image/jpeg"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/faces"
)

// TestExtractFramesSides: frames for faces are taken up to side, but not
// enlarged past the video's own size (640 px here) unless below floor;
// each frame has its time; the audio only when asked.
func TestExtractFramesSides(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	video := filepath.Join(t.TempDir(), "clip.mp4")
	if out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc=duration=6:size=640x360:rate=10",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", video).CombinedOutput(); err != nil {
		t.Skipf("cannot generate a test video: %v %s", err, out)
	}
	for _, c := range []struct{ side, floor, want int }{{1024, 512, 640}, {1024, 800, 800}, {320, 512, 320}, {512, 512, 512}} {
		f, err := extractFrames(context.Background(), "ffmpeg", video, t.TempDir(), 6000, 3, c.side, c.floor, 0, 60, false)
		if err != nil {
			t.Fatal(err)
		}
		img, err := jpeg.Decode(bytes.NewReader(f.Images[0]))
		if err != nil || img.Bounds().Dx() != c.want {
			t.Fatalf("side %d floor %d: %v %v, want %d px", c.side, c.floor, img.Bounds(), err, c.want)
		}
		if len(f.Images) != 3 || len(f.TimesMS) != 3 || f.TimesMS[0] != 0 || f.TimesMS[1] != 2000 || f.TimesMS[2] != 4000 || f.Audio != nil {
			t.Fatalf("%d frames at %v, %d audio bytes", len(f.Images), f.TimesMS, len(f.Audio))
		}
		_ = f.Close()
	}
}

// TestBestFaces: the best face of each person is kept (by quality), the
// others counted; the kept ones come back in frame order.
func TestBestFaces(t *testing.T) {
	vec := func(x, y float32) []float32 {
		v := make([]float32, faces.Dims)
		v[0], v[1] = x, y
		return v
	}
	face := func(sharp float32, v []float32) faces.Face { return faces.Face{Score: 1, Sharpness: sharp, Vector: v} }
	all := []frameFace{
		{frame: 0, idx: 0, face: face(40, vec(1, 0))},      // A, blurred
		{frame: 0, idx: 1, face: face(100, vec(0, 1))},     // B
		{frame: 1, idx: 0, face: face(90, vec(0.8, 0.6))},  // A again, sharper: 0.8 alike
		{frame: 2, idx: 0, face: face(100, vec(0.6, 0.8))}, // B again? 0.8 alike to B, 0.96 to A's best
	}
	kept, dup := bestFaces(all, 0.75)
	if dup != 2 || len(kept) != 2 || kept[0].frame != 0 || kept[0].idx != 1 || kept[1].frame != 1 {
		t.Fatalf("kept %+v, %d duplicates: want B (0/1) and A (1/0), 2 duplicates", kept, dup)
	}
	if kept, dup := bestFaces(all, 0.99); len(kept) != 4 || dup != 0 {
		t.Fatalf("at 0.99: %d kept, %d duplicates", len(kept), dup)
	}
	if kept, dup := bestFaces(nil, 0.6); len(kept) != 0 || dup != 0 {
		t.Fatal("no faces")
	}
}
