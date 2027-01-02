package media

import (
	"image"
	"testing"
)

func TestSideAt(t *testing.T) {
	for _, c := range []struct{ w, h, maxSide, width, want int }{
		{1080, 1350, 1024, 640, 800}, // Instagram's usual picture
		{1080, 1080, 1024, 640, 640}, // square
		{1920, 1080, 1024, 640, 640}, // wide
		{1080, 1920, 1024, 640, 0},   // a story is 576 wide as it is
		{600, 750, 1024, 640, 0},     // no wider than that
		{1080, 1350, 0, 640, 800},    // no limit
		{1080, 1350, 1024, 0, 0},     // not asked for
		{3000, 30000, 1024, 640, 0},  // a long screenshot
		{2000, 1000, 1024, 2000, 0},  // wider than it is sent
		{1080, 1440, 1024, 640, 853}, // three to four
		{640, 800, 1024, 640, 0},     // it is that one
		{1000, 1001, 1024, 640, 640}, // nearly square
	} {
		if got := sideAt(image.NewGray(image.Rect(0, 0, c.w, c.h)), c.maxSide, c.width); got != c.want {
			t.Errorf("%dx%d at most %d long and %d wide: %d, want %d", c.w, c.h, c.maxSide, c.width, got, c.want)
		}
	}
}
