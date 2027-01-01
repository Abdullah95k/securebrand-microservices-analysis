package media

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/abdullah95k/securebrand-microservices-analysis/internal/ametrics"
	"github.com/abdullah95k/securebrand-microservices-analysis/internal/core"
)

// A post's cover and its video in one request (analysis.media.video.
// with_cover, off by default). The platform counted 6,000 TikTok posts on 1
// January 2027: the cover alone had a name the video's result lacked in 33 of
// 100, so it isn't left out; but most of its price is the instructions, which
// the video's request pays for already.

const (
	// coverRecheck is how long a cover waits before it looks again what
	// became of its video. The video takes it along at any time.
	coverRecheck = time.Hour
	// coverPatience is the longest it waits, and coverEarly how long it
	// waits for a video that hasn't been announced.
	coverPatience = 24 * time.Hour
	coverEarly    = time.Hour
	// coverMargin: in its last hours it goes alone.
	coverMargin = 6 * time.Hour
)

// isCover reports whether a file is the cover of a post, one that may have a
// video (a page's or an account's banner has another role).
func isCover(j core.MediaJob) bool {
	_, kind, _ := strings.Cut(j.OwnerContentID, ":")
	return j.Kind == "image" && j.Role == "cover" && strings.HasPrefix(kind, "post:")
}

// coverWaits is how long a cover waits for its post's video to take it along;
// 0: it is read alone now.
func (w *Worker) coverWaits(ctx context.Context, j core.MediaJob) (time.Duration, error) {
	if !w.Cfg.Video.WithCover || !w.Cfg.Video.Enabled || !w.P.Cfg.Routes[core.RouteVideo].On() || !isCover(j) {
		return 0, nil
	}
	left := coverPatience
	if !j.ReceivedAt.IsZero() {
		left -= time.Since(j.ReceivedAt)
	}
	if !j.DeleteAfter.IsZero() {
		left = min(left, time.Until(j.DeleteAfter)-coverMargin)
	}
	if left <= 0 {
		return 0, nil
	}
	v, err := w.P.Store.PostVideo(ctx, j.OwnerContentID)
	switch {
	case err != nil:
		return 0, err
	case v.Waits:
		return min(left, coverRecheck), nil
	case v.Known || v.Photos || j.ReceivedAt.IsZero():
		return 0, nil
	}
	return max(min(left, coverEarly-time.Since(j.ReceivedAt)), 0), nil
}

// cover is a post's cover, leased and made ready for its video's request.
type cover struct {
	job   core.MediaJob
	image []byte
	codes []core.QRCode
}

// takeCover makes ready the cover that waits for a video, or returns nil: none
// waits, or it can't be read, and is then left to go its own way.
func (w *Worker) takeCover(ctx context.Context, video core.MediaJob) *cover {
	if !w.Cfg.Video.WithCover || video.OwnerContentID == "" {
		return nil
	}
	j, ok, err := w.P.Store.TakeCover(ctx, video.OwnerContentID, w.Cfg.Lease)
	if err != nil {
		slog.Warn("analysis: cover not looked up; its video is read without it", "media", video.MediaID, "err", err)
		return nil
	}
	if !ok {
		return nil
	}
	c := &cover{job: j}
	if w.policySkip(j) != "" || !w.readyCover(ctx, c) {
		w.leaveCover(ctx, c)
		return nil
	}
	return c
}

// readyCover reads a cover's picture, its QR codes and its faces.
func (w *Worker) readyCover(ctx context.Context, c *cover) bool {
	var buf bytes.Buffer
	_, err := w.Objects.Fetch(ctx, c.job.Bucket, c.job.Key, w.Cfg.ImageMaxBytes, &buf)
	if err == nil {
		img, faceImg, full, rerr := w.readImage(ctx, c.job, buf.Bytes())
		if err = rerr; err == nil {
			c.image = img
			if w.qrOn(c.job) {
				c.codes = readImageQR(c.job, full)
			}
			if w.facesOn(c.job) {
				err = w.findFaces(ctx, c.job, faceImg)
			}
		}
	}
	if err != nil {
		slog.Info("analysis: cover not read with its video", "media", c.job.MediaID, "err", err)
	}
	return err == nil
}

// leaveCover gives a cover back: it waits for its video again, or is read
// alone.
func (w *Worker) leaveCover(ctx context.Context, c *cover) {
	if err := w.P.Store.ReleaseMedia(context.WithoutCancel(ctx), c.job.MediaID, 0); err != nil {
		slog.Error("analysis: media job not released", "media", c.job.MediaID, "err", err)
	}
}

// countCover counts a cover read with its video.
func countCover(j *core.MediaJob) {
	if j != nil {
		ametrics.Media.WithLabelValues(j.Kind, "read_with_video").Inc()
	}
}
