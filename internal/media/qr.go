package media

import (
	"bytes"
	"errors"
	"image"
	"log/slog"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/qr"
)

// qrLimit is how long the QR codes of one file may take. A photo of 12
// megapixels takes well under a second. (Tests give it more: they run on
// busy machines, some with the race detector.)
var qrLimit = 5 * time.Second

// qrOn reports whether a file's QR codes are read (the owner's D-109):
// analysis.media.qr on, and not a profile picture or a thumbnail.
func (w *Worker) qrOn(j core.MediaJob) bool {
	if !w.Cfg.QR.Enabled {
		return false
	}
	for _, s := range []string{j.Role, j.Kind} {
		switch s {
		case "profile_picture", "profile_pic", "thumbnail":
			return false
		}
	}
	return true
}

// qrFrameSide is the size a video's frames are taken at a second time for
// the QR reader; 0 when its frames are that large already, or aren't read.
func (w *Worker) qrFrameSide(j core.MediaJob) int {
	if !w.qrOn(j) || w.frameSide(j) >= w.Cfg.QR.FrameSide {
		return 0
	}
	return w.Cfg.QR.FrameSide
}

// readImageQR reads an image's QR codes at its full size. A failure costs
// the file nothing: it is analysed without them.
func readImageQR(j core.MediaJob, img image.Image) []core.QRCode {
	texts, err := qr.Read(img, qrLimit)
	return countQR(j, addQR(nil, texts, 0), err)
}

// readVideoQR reads the codes in a video's frames, each code once, with the
// time of the first frame it is in.
func readVideoQR(j core.MediaJob, f *Frames) []core.QRCode {
	frames := f.Large
	if len(frames) == 0 {
		frames = f.Images
	}
	var codes []core.QRCode
	var failed error
	until := time.Now().Add(qrLimit)
	for i, b := range frames {
		left := time.Until(until)
		if left <= 0 {
			failed = qr.ErrCrowded
			break
		}
		img, _, err := image.Decode(bytes.NewReader(b))
		if err != nil {
			failed = err
			continue
		}
		texts, err := qr.Read(img, left)
		if err != nil {
			failed = err
		}
		var at int64
		if i < len(f.TimesMS) {
			at = f.TimesMS[i]
		}
		codes = addQR(codes, texts, at)
	}
	return countQR(j, codes, failed)
}

func addQR(codes []core.QRCode, texts []string, atMS int64) []core.QRCode {
	for _, t := range texts {
		c := qr.Parse(t)
		c.FrameMS = atMS
		codes = qr.Add(codes, c)
	}
	return codes
}

// countQR counts the file and its codes. What a code holds is never logged.
func countQR(j core.MediaJob, codes []core.QRCode, err error) []core.QRCode {
	outcome := "none"
	switch {
	case errors.Is(err, qr.ErrCrowded):
		outcome = "gave_up"
	case err != nil:
		outcome = "failed"
	case len(codes) > 0:
		outcome = "found"
	}
	if err != nil {
		slog.Info("analysis: QR codes not all read", "media", j.MediaID, "platform", j.Platform, "err", err)
	}
	ametrics.QRFiles.WithLabelValues(outcome).Inc()
	for _, c := range codes {
		ametrics.QRCodes.WithLabelValues(c.Kind).Inc()
	}
	return codes
}
