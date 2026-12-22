// Package qr reads QR codes in images and says what each one holds (the
// owner's D-109). It opens no link and asks no one: the codes are read by
// an open library, on this machine.
package qr

import (
	"errors"
	"fmt"
	"image"
	"image/color"
	"time"

	"github.com/makiuchi-d/gozxing"
	multi "github.com/makiuchi-d/gozxing/multi/qrcode/detector"
	"github.com/makiuchi-d/gozxing/qrcode/decoder"
	"github.com/makiuchi-d/gozxing/qrcode/detector"
)

// MaxCodes caps the codes kept of one image or video: a sheet of codes
// must not fill a record.
const MaxCodes = 20

// maxMarks caps the corner marks (three in each code) an image may have:
// every three of them are tried together, so a picture filled with them
// would keep the reader busy for minutes.
const maxMarks = 300

// ErrCrowded means the reader gave up: the picture has too many marks that
// look like a code's corners, or reading it took too long. The codes read
// until then are returned with it.
var ErrCrowded = errors.New("qr: too much in the picture to read")

// Read returns the text of each QR code in the image, each once, at most
// MaxCodes; none is no error. Light codes on a dark ground are looked for
// when there is no dark one. It stops about limit after it starts.
func Read(img image.Image, limit time.Duration) (texts []string, err error) {
	// The library is given whatever people post: a picture it can't cope
	// with must not stop the worker.
	defer func() {
		r := recover()
		if e, ok := r.(error); ok && errors.Is(e, ErrCrowded) {
			err = ErrCrowded
		} else if r != nil {
			texts, err = nil, fmt.Errorf("qr: reader failed: %v", r)
		}
	}()
	until := time.Now().Add(limit)
	src, err := luminance(img)
	if err != nil {
		return nil, err
	}
	for _, s := range []gozxing.LuminanceSource{src, gozxing.NewInvertedLuminanceSource(src)} {
		if texts, err = read(s, until); err != nil || len(texts) > 0 {
			return texts, err
		}
	}
	return nil, nil
}

// read does what the library's reader for several codes does, with a limit
// on the marks and on the time.
func read(src gozxing.LuminanceSource, until time.Time) ([]string, error) {
	bmp, err := gozxing.NewBinaryBitmap(gozxing.NewHybridBinarizer(src))
	if err != nil {
		return nil, err
	}
	bits, err := bmp.GetBlackMatrix()
	if err != nil {
		return nil, notFound(err)
	}
	marks := 0
	finder := multi.NewMultiFinderPatternFinder(bits, func(gozxing.ResultPoint) {
		if marks++; marks > maxMarks || marks%16 == 0 && time.Now().After(until) {
			panic(ErrCrowded) // the only way out of the library's search; Read recovers it
		}
	})
	infos, err := finder.FindMulti(map[gozxing.DecodeHintType]interface{}{gozxing.DecodeHintType_TRY_HARDER: true})
	if err != nil {
		return nil, notFound(err)
	}
	var out []string
	seen := map[string]bool{}
	used := map[*detector.FinderPattern]bool{}
	det, dec := detector.NewDetector(bits), decoder.NewDecoder()
	for _, in := range infos {
		if len(out) >= MaxCodes {
			break
		}
		if time.Now().After(until) {
			return out, ErrCrowded
		}
		corners := [3]*detector.FinderPattern{in.GetBottomLeft(), in.GetTopLeft(), in.GetTopRight()}
		if used[corners[0]] || used[corners[1]] || used[corners[2]] {
			continue // part of a code already read
		}
		found, err := det.ProcessFinderPatternInfo(in)
		if err != nil {
			continue
		}
		res, err := dec.Decode(found.GetBits(), nil)
		if err != nil || res.HasStructuredAppend() {
			continue // not a code after all, or one part of a text split over several
		}
		for _, c := range corners {
			used[c] = true
		}
		if t := res.GetText(); t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out, nil
}

// notFound turns "nothing found" into no error.
func notFound(err error) error {
	var none gozxing.ReaderException
	if errors.As(err, &none) {
		return nil
	}
	return err
}

// luminance is the image in grey. A JPEG's own brightness plane is used as
// it is.
func luminance(img image.Image) (gozxing.LuminanceSource, error) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil, errors.New("qr: empty image")
	}
	switch m := img.(type) {
	case *image.YCbCr:
		at := m.YOffset(b.Min.X, b.Min.Y)
		return gozxing.NewPlanarYUVLuminanceSource(m.Y[at:], m.YStride, h, 0, 0, w, h, false)
	case *image.Gray:
		at := m.PixOffset(b.Min.X, b.Min.Y)
		return gozxing.NewPlanarYUVLuminanceSource(m.Pix[at:], m.Stride, h, 0, 0, w, h, false)
	}
	grey := make([]byte, w*h)
	for y := range h {
		for x := range w {
			// Transparent parts are white: a code is often black on nothing.
			r, g, bl, a := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
			rest := 0xffff - a
			grey[y*w+x] = color.GrayModel.Convert(color.RGBA64{R: uint16(r + rest), G: uint16(g + rest), B: uint16(bl + rest), A: 0xffff}).(color.Gray).Y // #nosec G115 -- each at most 0xffff
		}
	}
	return gozxing.NewPlanarYUVLuminanceSource(grey, w, h, 0, 0, w, h, false)
}
