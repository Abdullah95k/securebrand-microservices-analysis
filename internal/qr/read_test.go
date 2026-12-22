package qr

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/makiuchi-d/gozxing"
	"github.com/makiuchi-d/gozxing/qrcode"
)

const enough = 30 * time.Second

func code(t *testing.T, text string, side int) image.Image {
	t.Helper()
	m, err := qrcode.NewQRCodeWriter().Encode(text, gozxing.BarcodeFormat_QR_CODE, side, side, nil)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// poster is a busy picture with codes on it, as a phone's JPEG.
func poster(t *testing.T, w, h int, codes map[image.Point]image.Image) image.Image {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	rng := rand.New(rand.NewPCG(1, 2))
	for range 400 {
		x, y := rng.IntN(w), rng.IntN(h)
		c := color.RGBA{uint8(rng.IntN(256)), uint8(rng.IntN(256)), uint8(rng.IntN(256)), 255} // #nosec G115 -- below 256
		draw.Draw(img, image.Rect(x, y, x+10+rng.IntN(150), y+10+rng.IntN(150)), image.NewUniform(c), image.Point{}, draw.Src)
	}
	for at, c := range codes {
		draw.Draw(img, c.Bounds().Add(at), c, image.Point{}, draw.Src)
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatal(err)
	}
	out, err := jpeg.Decode(&b)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRead(t *testing.T) {
	link, arabic := "https://example.iq/offer", "خصم خمسون بالمئة"
	got, err := Read(poster(t, 1080, 1350, map[image.Point]image.Image{
		{100, 100}: code(t, link, 220), {600, 800}: code(t, arabic, 260), {700, 100}: code(t, link, 200)}), enough)
	slices.Sort(got)
	if err != nil || !slices.Equal(got, []string{link, arabic}) {
		t.Fatalf("poster: %q %v", got, err)
	}
	if got, err := Read(poster(t, 1080, 1350, nil), enough); err != nil || len(got) != 0 {
		t.Fatalf("no code: %q %v", got, err)
	}
	if got, err := Read(image.NewGray(image.Rect(0, 0, 3, 3)), enough); err != nil || len(got) != 0 {
		t.Fatalf("tiny: %q %v", got, err)
	}
	if _, err := Read(image.NewGray(image.Rectangle{}), enough); err == nil {
		t.Fatal("empty image: no error")
	}

	src := code(t, link, 200)
	b := src.Bounds()
	white, clear, grey := image.NewRGBA(b), image.NewNRGBA(b), image.NewGray(image.Rect(-50, -50, 250, 250))
	draw.Draw(grey, grey.Bounds(), image.White, image.Point{}, draw.Src)
	for y := range b.Dy() {
		for x := range b.Dx() {
			dark := color.GrayModel.Convert(src.At(x, y)).(color.Gray).Y < 128
			white.Set(x, y, color.RGBA{30, 0, 90, 255})
			if dark {
				white.Set(x, y, color.White)
				clear.Set(x, y, color.Black)
				grey.Set(x, y, color.Black)
			}
		}
	}
	for name, img := range map[string]image.Image{"light on dark": white, "on nothing": clear, "grey": grey, "part of an image": grey.SubImage(image.Rect(-20, -20, 220, 220))} {
		if got, err := Read(img, enough); err != nil || !slices.Equal(got, []string{link}) {
			t.Errorf("%s: %q %v", name, got, err)
		}
	}
}

// A picture made of a code's corner marks must not keep the worker busy:
// every three of them could be a code.
func TestReadGivesUp(t *testing.T) {
	corners := func(gap int) image.Image {
		img := image.NewGray(image.Rect(0, 0, 1350, 1350))
		draw.Draw(img, img.Bounds(), image.White, image.Point{}, draw.Src)
		for y := 4; y+21 < 1350; y += gap {
			for x := 4; x+21 < 1350; x += gap {
				at := image.Rect(x, y, x+21, y+21)
				draw.Draw(img, at, image.Black, image.Point{}, draw.Src)
				draw.Draw(img, at.Inset(3), image.White, image.Point{}, draw.Src)
				draw.Draw(img, at.Inset(6), image.Black, image.Point{}, draw.Src)
			}
		}
		return img
	}
	for name, c := range map[string]struct {
		gap   int
		limit time.Duration
	}{"too many marks": {40, enough}, "out of time": {79, 300 * time.Millisecond}} {
		at := time.Now()
		got, err := Read(corners(c.gap), c.limit)
		if !errors.Is(err, ErrCrowded) || len(got) != 0 {
			t.Errorf("%s: %q %v", name, got, err)
		}
		if took := time.Since(at); took > 15*time.Second {
			t.Errorf("%s: took %v", name, took)
		}
	}
}
