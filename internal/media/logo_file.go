package media

import (
	"bytes"
	"context"
	"errors"
	"image"
	"os"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// The longer side of what the logo finder looks at (it finds the places at
// 960 pixels and takes their fingerprints from the picture itself), and of
// the copy for a person's page.
const (
	logoSide     = 2048
	logoCopySide = 900
)

// LogoFile is a stored file as the logo finder looks at it: a picture, or a
// video's middle frame.
type LogoFile struct {
	Data []byte // a JPEG
	Copy []byte // a smaller one, only when asked for
	// Frame and FrameMS: which frame of a video, and its time.
	Frame   int
	FrameMS int64
}

// LogoFile fetches a file for the logo finder's test. It is nil when the
// file is gone or can't be read; an error is something else and may pass.
func (w *Worker) LogoFile(ctx context.Context, j core.MediaJob, withCopy bool) (*LogoFile, error) {
	f, full, err := w.logoPicture(ctx, j)
	if err != nil {
		for _, skip := range []error{ErrGone, ErrTooLarge, ErrUndecodable, ErrNotReadYet, errNoFrames} {
			if errors.Is(err, skip) {
				return nil, nil
			}
		}
		return nil, err
	}
	if f.Data, err = shrink(full, logoSide); err != nil {
		return nil, err
	}
	if withCopy {
		f.Copy, err = shrink(full, logoCopySide)
	}
	return f, err
}

var errNoFrames = errors.New("media: a video without a frame to read")

func (w *Worker) logoPicture(ctx context.Context, j core.MediaJob) (*LogoFile, image.Image, error) {
	if !j.IsVideo() {
		var buf bytes.Buffer
		if _, err := w.Objects.Fetch(ctx, j.Bucket, j.Key, w.Cfg.ImageMaxBytes, &buf); err != nil {
			return nil, nil, err
		}
		_, _, full, err := w.readImage(ctx, j, buf.Bytes())
		return &LogoFile{}, full, err
	}
	path, err := w.fetchVideo(ctx, j)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = os.Remove(path) }()
	v := w.Cfg.Video
	vctx, cancel := context.WithTimeout(ctx, v.Timeout)
	defer cancel()
	fr, err := extractFrames(vctx, v.FFmpeg, path, v.TempDir, j.DurationMS, v.MaxFrames, 1024, v.FrameSide, 0, v.MaxSeconds, false)
	switch {
	case ctx.Err() != nil:
		return nil, nil, ctx.Err()
	case errors.Is(err, ErrNoFFmpeg):
		return nil, nil, err
	case err != nil:
		return nil, nil, errNoFrames
	}
	defer func() { _ = fr.Close() }()
	if len(fr.Images) == 0 {
		return nil, nil, errNoFrames
	}
	n := len(fr.Images) / 2
	full, err := decode(fr.Images[n], w.Cfg.ImageMaxPixels)
	if err != nil {
		return nil, nil, err
	}
	f := &LogoFile{Frame: n}
	if n < len(fr.TimesMS) {
		f.FrameMS = fr.TimesMS[n]
	}
	return f, full, nil
}
