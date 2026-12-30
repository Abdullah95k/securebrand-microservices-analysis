package media_test

import (
	"bytes"
	"context"
	"image"
	"os"
	"testing"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// TestLogoFile: what the logo finder looks at of a picture and of a video.
func TestLogoFile(t *testing.T) {
	_, w, _, files := setup(t)
	ctx := context.Background()
	video, err := os.ReadFile(testVideo(t)) // #nosec G304 -- the test's own video
	if err != nil {
		t.Fatal(err)
	}
	files["b/v"], files["b/broken"] = video, []byte("nope")
	f, err := w.LogoFile(ctx, core.MediaJob{MediaID: "v", Kind: "video", Bucket: "b", Key: "v", DurationMS: 6000}, true)
	if err != nil || f == nil {
		t.Fatal(f, err)
	}
	if f.Frame == 0 || f.FrameMS < 1500 || f.FrameMS > 4500 {
		t.Errorf("frame %d at %d ms isn't from the middle", f.Frame, f.FrameMS)
	}
	for name, b := range map[string][]byte{"picture": f.Data, "copy": f.Copy} {
		if c, kind, err := image.DecodeConfig(bytes.NewReader(b)); err != nil || kind != "jpeg" || c.Width != 640 {
			t.Errorf("the video's %s: %s, %d wide (%v)", name, kind, c.Width, err)
		}
	}
	for _, j := range []core.MediaJob{
		{MediaID: "gone", Kind: "image", Bucket: "b", Key: "gone"},
		{MediaID: "broken", Kind: "image", Bucket: "b", Key: "broken"},
		{MediaID: "broken", Kind: "video", Bucket: "b", Key: "broken"},
	} {
		if f, err := w.LogoFile(ctx, j, false); err != nil || f != nil {
			t.Errorf("%s %s: %v, %v; want nothing and no error", j.Kind, j.MediaID, f, err)
		}
	}
}
