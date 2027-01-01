package media

import (
	"bytes"
	"image"
	"image/jpeg"
	"testing"
)

// A copy for a person's page has the pixels of an 800 square at most, in the
// picture's own shape, and a small picture isn't made larger.
func TestTrialCopy(t *testing.T) {
	for _, c := range []struct{ w, h, wantW, wantH int }{{2000, 2000, 800, 800}, {1080, 2340, 543, 1177}, {1920, 1080, 1066, 599}, {300, 200, 300, 200}} {
		var b bytes.Buffer
		if err := jpeg.Encode(&b, image.NewGray(image.Rect(0, 0, c.w, c.h)), nil); err != nil {
			t.Fatal(err)
		}
		got, err := TrialCopy(b.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		x, err := jpeg.DecodeConfig(bytes.NewReader(got))
		if err != nil || max(x.Width-c.wantW, c.wantW-x.Width, x.Height-c.wantH, c.wantH-x.Height) > 1 {
			t.Errorf("%d×%d became %d×%d: %v", c.w, c.h, x.Width, x.Height, err)
		}
	}
	if _, err := TrialCopy([]byte("no picture")); err == nil {
		t.Error("took what isn't a picture")
	}
}
